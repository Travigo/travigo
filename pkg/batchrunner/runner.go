package batchrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/manager"
)

const smartPreparationBatchSize = 10

type Runner struct {
	config   Config
	store    *Store
	executor TaskExecutor

	mu     sync.Mutex
	active map[string]*activeRun

	databaseMu      sync.Mutex
	databaseReady   bool
	databaseConnect func() error
	canPrepare      func(*datasets.DataSet) bool
	prepareSource   func(context.Context, *datasets.DataSet, bool, *os.File) (bool, string, error)
	datasetsOnce    sync.Once
	datasetsByID    map[string]datasets.DataSet
}

type activeRun struct {
	run    *Run
	mu     sync.Mutex
	cancel context.CancelFunc
}

func NewRunner(config Config, store *Store, executor TaskExecutor) *Runner {
	return &Runner{
		config:          config,
		store:           store,
		executor:        executor,
		active:          map[string]*activeRun{},
		databaseConnect: database.Connect,
		canPrepare:      manager.CanPrepareDatasetSource,
		prepareSource:   manager.PrepareDatasetSource,
	}
}

func (r *Runner) StartRun(options RunOptions) (*Run, error) {
	options = defaultRunOptions(options)
	if options.SmartMode && r.config.ArtifactBaseURL == "" {
		return nil, errors.New("smart mode requires an internal artifact URL")
	}
	runID := newRunID()

	r.mu.Lock()
	if !r.config.AllowConcurrentRuns && len(r.active) > 0 {
		r.mu.Unlock()
		return nil, errors.New("a batch run is already active")
	}
	r.active[runID] = nil
	r.mu.Unlock()

	plan := BuildPlan()
	run := &Run{
		ID:        runID,
		Status:    RunStatusPending,
		Options:   options,
		Tasks:     BuildRunTasks(plan, options),
		CreatedAt: time.Now().UTC(),
	}
	for i := range run.Tasks {
		path, err := r.store.PrepareLog(run.ID, run.Tasks[i].ID)
		if err != nil {
			r.clearActive(run.ID)
			return nil, err
		}
		run.Tasks[i].LogPath = path
	}

	if len(run.Tasks) == 0 {
		r.clearActive(run.ID)
		return nil, errors.New("no tasks selected")
	}

	if err := r.store.SaveRun(run); err != nil {
		r.clearActive(run.ID)
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	active := &activeRun{run: run, cancel: cancel}
	response := *run
	response.Tasks = append([]Task(nil), run.Tasks...)
	r.mu.Lock()
	r.active[run.ID] = active
	r.mu.Unlock()
	go r.executeRun(ctx, active)

	return &response, nil
}

// ResumeRuns reconnects the runner to unfinished work recorded on persistent storage.
// Kubernetes Jobs outlive this process, so running tasks attach to their existing Job.
func (r *Runner) ResumeRuns() error {
	runs, err := r.store.ListRuns()
	if err != nil {
		return err
	}

	for i := range runs {
		run := &runs[i]
		if run.Status != RunStatusPending && run.Status != RunStatusRunning {
			continue
		}

		ctx, cancel := context.WithCancel(context.Background())
		r.mu.Lock()
		if _, exists := r.active[run.ID]; exists {
			r.mu.Unlock()
			cancel()
			continue
		}
		active := &activeRun{run: run, cancel: cancel}
		r.active[run.ID] = active
		if run.CancelRequested {
			cancel()
		}
		r.mu.Unlock()
		go r.executeRun(ctx, active)
	}

	return nil
}

func (r *Runner) CancelRun(id string) error {
	r.mu.Lock()
	active := r.active[id]
	r.mu.Unlock()
	if active == nil {
		run, err := r.store.LoadRun(id)
		if err != nil {
			return err
		}
		if isTerminalRunStatus(run.Status) {
			return nil
		}
		return errors.New("batch run is not active")
	}

	active.mu.Lock()
	defer active.mu.Unlock()
	run := active.run
	if isTerminalRunStatus(run.Status) || run.CancelRequested {
		return nil
	}
	run.CancelRequested = true
	if err := r.store.SaveRun(run); err != nil {
		run.CancelRequested = false
		return fmt.Errorf("persist cancellation request: %w", err)
	}
	active.cancel()
	return nil
}

// RetryRun starts a new run using the options saved on a completed run.
func (r *Runner) RetryRun(id string) (*Run, error) {
	original, err := r.store.LoadRun(id)
	if err != nil {
		return nil, err
	}
	if !isTerminalRunStatus(original.Status) {
		return nil, errors.New("batch run is not complete")
	}
	return r.StartRun(original.Options)
}

func (r *Runner) clearActive(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, id)
}

func (r *Runner) executeRun(ctx context.Context, active *activeRun) {
	run, runMu := active.run, &active.mu
	defer active.cancel()
	defer r.clearActive(run.ID)

	runMu.Lock()
	if run.StartedAt == nil {
		started := time.Now().UTC()
		run.StartedAt = &started
	}
	run.Status = RunStatusRunning
	run.Error = ""
	_ = r.store.SaveRun(run)
	runMu.Unlock()

	failed := false
	blocked := map[TaskKind]bool{}
	blockedGroups := map[string]bool{}
	for _, stage := range buildStages(run.Tasks) {
		if ctx.Err() != nil {
			break
		}
		first := run.Tasks[stage[0]]
		kind := first.Kind
		if (kind == TaskKindDataset && blockedGroups[first.Size]) || blocked[kind] || (failed && !run.Options.ContinueOnFailure) {
			r.markStageSkipped(run, runMu, stage)
			continue
		}
		if r.executeStage(ctx, run, runMu, stage) || (kind != TaskKindDataset && first.Status == TaskStatusSkipped) {
			failed = true
			// Independent feeds can continue, but never publish derived data over failed prerequisites.
			switch kind {
			case TaskKindRemoveRetiredDatasets:
				blocked[TaskKindLinkStops], blocked[TaskKindLinkServices] = true, true
				fallthrough
			case TaskKindLinkStops, TaskKindLinkServices:
				blockedGroups[journeyEnrichmentGroup] = true
				blocked[TaskKindLinkJourneys] = true
				fallthrough
			case TaskKindLinkJourneys:
				blockedGroups[enrichmentGroup] = true
				blocked[TaskKindStopServices] = true
				fallthrough
			case TaskKindStopServices:
				blocked[TaskKindLinkTransfers], blocked[TaskKindIndexStops] = true, true
			}
		}
	}

	jobsStopped := false
	for {
		runMu.Lock()
		if run.CancelRequested && !jobsStopped {
			runMu.Unlock()
			r.stopRunJobs(run)
			jobsStopped = true
			continue
		}

		finished := time.Now().UTC()
		run.FinishedAt = &finished
		switch {
		case run.CancelRequested:
			run.Status = RunStatusCancelled
			for i := range run.Tasks {
				task := &run.Tasks[i]
				switch task.Status {
				case TaskStatusPending, TaskStatusChecking, TaskStatusRunning:
					task.Status = TaskStatusCancelled
					task.FinishedAt = &finished
					task.Error = "run cancelled"
				}
			}
		case failed:
			run.Status = RunStatusFailed
		default:
			run.Status = RunStatusSucceeded
		}
		err := r.store.SaveRun(run)
		if err != nil {
			run.Status = RunStatusRunning
			run.FinishedAt = nil
		}
		runMu.Unlock()
		if err == nil {
			break
		}
		log.Error().Err(err).Str("run", run.ID).Msg("Unable to save terminal run state; retrying")
		time.Sleep(2 * time.Second)
	}

	if err := r.store.RemoveRunArtifacts(run.ID); err != nil {
		log.Warn().Err(err).Str("run", run.ID).Msg("Unable to clean completed run artifacts")
	}
}

func (r *Runner) stopRunJobs(run *Run) {
	var jobs []string
	for _, task := range run.Tasks {
		if task.Status == TaskStatusRunning && task.JobName != "" {
			jobs = append(jobs, task.JobName)
		}
	}
	for len(jobs) > 0 {
		remaining := jobs[:0]
		for _, job := range jobs {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := r.executor.DeleteJob(ctx, job)
			cancel()
			if err != nil {
				log.Warn().Err(err).Str("job", job).Msg("Unable to confirm Job cancellation; retrying")
				remaining = append(remaining, job)
			}
		}
		jobs = remaining
		if len(jobs) > 0 {
			time.Sleep(2 * time.Second)
		}
	}
}

func (r *Runner) executeStage(ctx context.Context, run *Run, runMu *sync.Mutex, indexes []int) bool {
	if len(indexes) == 0 {
		return false
	}
	if run.Options.SmartMode && r.config.ArtifactBaseURL != "" && run.Tasks[indexes[0]].Kind == TaskKindDataset {
		return r.executeSmartStage(ctx, run, runMu, indexes)
	}

	failed := false
	ready := make([]int, 0, len(indexes))
	for _, index := range indexes {
		switch run.Tasks[index].Status {
		case TaskStatusSucceeded, TaskStatusSkipped, TaskStatusCancelled:
			continue
		case TaskStatusFailed, TaskStatusMissing:
			failed = true
			continue
		}
		ready = append(ready, index)
	}
	return r.executeIndexes(ctx, run, runMu, ready) || failed
}

// A prepared source occupies its slot until handed to an import worker. This
// bounds staged files while letting fast feeds pass a slow download or job.
func (r *Runner) executeSmartStage(ctx context.Context, run *Run, runMu *sync.Mutex, indexes []int) bool {
	if len(indexes) == 0 {
		return false
	}
	var preparing, importing sync.WaitGroup
	var failed atomic.Bool
	slots := make(chan struct{}, smartPreparationBatchSize)
	jobs := make(chan struct{}, stageConcurrency(run.Options, run.Tasks[indexes[0]]))
	connect := sync.OnceValue(r.connectDatabase)
	launch := func(index int) {
		jobs <- struct{}{}
		importing.Go(func() {
			defer func() { <-jobs }()
			if r.executeTask(ctx, run, runMu, index) {
				failed.Store(true)
			}
		})
	}
	// Checking is transient. Persist progress in groups, keeping every staged
	// artifact and job transition durable independently.
	checking := 0
	saveChecks := func() {
		if err := r.store.SaveRun(run); err != nil {
			log.Warn().Err(err).Msg("Unable to save source checking progress")
		}
		checking = 0
	}
	// Reattach running jobs first so they count towards the concurrency limit.
	for _, running := range []bool{true, false} {
		for _, index := range indexes {
			task := &run.Tasks[index]
			runMu.Lock()
			status := task.Status
			runMu.Unlock()
			if (status == TaskStatusRunning) != running || ctx.Err() != nil {
				continue
			}
			switch status {
			case TaskStatusSucceeded, TaskStatusSkipped, TaskStatusCancelled:
				continue
			case TaskStatusFailed, TaskStatusMissing:
				failed.Store(true)
				continue
			}
			if task.ArtifactToken != "" {
				keep, err := r.keepStagedTask(ctx, run.ID, task)
				if err != nil {
					if ctx.Err() == nil {
						runMu.Lock()
						r.finishPreparation(run, task, TaskStatusFailed, err.Error())
						runMu.Unlock()
						failed.Store(true)
					}
					continue
				}
				if keep {
					launch(index)
					continue
				}
				runMu.Lock()
				clearStagedSource(task)
				runMu.Unlock()
				if running {
					continue
				}
			}
			dataset, ok := r.dataset(task.DatasetID)
			if running || !ok || !r.canPrepare(&dataset) {
				launch(index)
				continue
			}
			slots <- struct{}{}
			if ctx.Err() != nil {
				break
			}
			runMu.Lock()
			task.Status = TaskStatusChecking
			checking++
			if checking == smartPreparationBatchSize {
				saveChecks()
			}
			runMu.Unlock()
			preparing.Go(func() {
				defer func() { <-slots }()
				var token string
				err := connect()
				if err == nil {
					token, err = r.store.StageArtifact(run.ID, func(file *os.File) (bool, string, error) {
						return r.prepareSource(ctx, &dataset, run.Options.ForceImport, file)
					})
				}
				if ctx.Err() != nil {
					return
				}
				runMu.Lock()
				switch {
				case err != nil:
					status := TaskStatusFailed
					if errors.Is(err, manager.ErrDatasetSourceNotFound) {
						status = TaskStatusMissing
					}
					r.finishPreparation(run, task, status, "source preparation failed: "+err.Error())
					failed.Store(true)
				case token == "":
					r.finishPreparation(run, task, TaskStatusSkipped, "dataset source is unchanged; import skipped")
				default:
					task.Status = TaskStatusPending
					task.ArtifactToken = token
					source := strings.TrimRight(r.config.ArtifactBaseURL, "/") + "/artifacts/" + run.ID + "/" + token
					task.Args = append(task.Args, "--source-override", source)
					if err := r.store.SaveRun(run); err != nil {
						_ = r.store.RemoveArtifact(run.ID, token)
						clearStagedSource(task)
						r.finishPreparation(run, task, TaskStatusFailed, "persist staged source: "+err.Error())
						failed.Store(true)
					} else {
						runMu.Unlock()
						launch(index)
						return
					}
				}
				runMu.Unlock()
			})
		}
	}
	if checking > 0 {
		runMu.Lock()
		saveChecks()
		runMu.Unlock()
	}
	preparing.Wait()
	importing.Wait()
	return failed.Load()
}

func (r *Runner) keepStagedTask(ctx context.Context, runID string, task *Task) (bool, error) {
	exists, err := r.store.artifactExists(runID, task.ArtifactToken)
	if err != nil || exists || task.Status != TaskStatusRunning {
		return exists, err
	}
	// An existing Job still has its original URL and may already have fetched the feed.
	// Only check the publisher again if the old Job is absent.
	for {
		exists, err := r.executor.JobExists(ctx, task.JobName)
		if err == nil {
			return exists, nil
		}
		log.Warn().Err(err).Str("job", task.JobName).Msg("Unable to check Job before restaging; retrying")
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func clearStagedSource(task *Task) {
	task.ArtifactToken = ""
	if i := slices.Index(task.Args, "--source-override"); i >= 0 {
		task.Args = slices.Delete(task.Args, i, min(i+2, len(task.Args)))
	}
	task.Status = TaskStatusPending
	task.JobName = ""
	task.PodStatus = ""
}

func stageConcurrency(options RunOptions, task Task) int {
	if !options.SmartMode {
		return max(1, options.MaxActiveTasks)
	}
	if task.Kind == TaskKindDataset {
		switch task.Size {
		case "", "small":
			return 3
		case "medium":
			return 2
		}
	}
	return 1
}

func (r *Runner) executeIndexes(ctx context.Context, run *Run, runMu *sync.Mutex, indexes []int) bool {
	if len(indexes) == 0 {
		return false
	}
	maxActive := min(len(indexes), stageConcurrency(run.Options, run.Tasks[indexes[0]]))
	jobs := make(chan int)
	var wg sync.WaitGroup
	var failedMu sync.Mutex
	failed := false
	worker := func() {
		defer wg.Done()
		for index := range jobs {
			if ctx.Err() != nil {
				continue
			}
			if r.executeTask(ctx, run, runMu, index) {
				failedMu.Lock()
				failed = true
				failedMu.Unlock()
			}
		}
	}
	for i := 0; i < maxActive; i++ {
		wg.Add(1)
		go worker()
	}
	for _, index := range indexes {
		jobs <- index
	}
	close(jobs)
	wg.Wait()
	return failed
}

func (r *Runner) dataset(identifier string) (datasets.DataSet, bool) {
	r.datasetsOnce.Do(func() {
		r.datasetsByID = make(map[string]datasets.DataSet)
		for _, dataset := range manager.GetRegisteredDataSets() {
			r.datasetsByID[dataset.Identifier] = dataset
		}
	})
	dataset, ok := r.datasetsByID[identifier]
	return dataset, ok
}

func (r *Runner) connectDatabase() error {
	r.databaseMu.Lock()
	defer r.databaseMu.Unlock()
	if r.databaseReady {
		return nil
	}
	if r.databaseConnect == nil {
		return nil
	}
	if err := r.databaseConnect(); err != nil {
		return err
	}
	r.databaseReady = true
	return nil
}

func (r *Runner) finishPreparation(run *Run, task *Task, status TaskStatus, message string) {
	now := time.Now().UTC()
	task.Status = status
	task.FinishedAt = &now
	task.Error = message
	_ = r.store.SaveRun(run)
	writeTaskReason(task.LogPath, message)
}

func writeTaskReason(path, message string) {
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(file, message)
	_ = file.Close()
}

func (r *Runner) executeTask(ctx context.Context, run *Run, runMu *sync.Mutex, index int) bool {
	now := time.Now().UTC()
	runMu.Lock()
	if run.CancelRequested || ctx.Err() != nil {
		runMu.Unlock()
		return false
	}
	recovering := run.Tasks[index].Status == TaskStatusRunning
	if run.Tasks[index].JobName == "" {
		run.Tasks[index].JobName = jobNameForTask(run.ID, run.Tasks[index].ID)
	}
	run.Tasks[index].Status = TaskStatusRunning
	if !recovering {
		run.Tasks[index].PodStatus = PodStatusPending
	}
	if run.Tasks[index].StartedAt == nil {
		run.Tasks[index].StartedAt = &now
	}
	run.Tasks[index].Error = ""
	task := run.Tasks[index]
	if err := r.store.SaveRun(run); err != nil && !recovering {
		r.finishPreparation(run, &run.Tasks[index], TaskStatusFailed, "persist job start: "+err.Error())
		runMu.Unlock()
		return true
	}
	runMu.Unlock()

	updatePod := func(observation PodObservation) {
		runMu.Lock()
		defer runMu.Unlock()
		if run.CancelRequested || ctx.Err() != nil || run.Tasks[index].Status != TaskStatusRunning {
			return
		}
		changed := false
		if observation.Status != "" && run.Tasks[index].PodStatus != observation.Status {
			run.Tasks[index].PodStatus = observation.Status
			changed = true
		}
		if observation.PodName != "" {
			changed = mergeTaskAttempt(&run.Tasks[index], observation) || changed
		}
		if changed {
			_ = r.store.SaveRun(run)
		}
	}
	exitCode, err := r.executor.RunTask(ctx, run.ID, &task, task.LogPath, recovering, updatePod)

	finished := time.Now().UTC()
	runMu.Lock()
	run.Tasks[index].JobName = task.JobName
	run.Tasks[index].FinishedAt = &finished
	run.Tasks[index].ExitCode = &exitCode
	if run.CancelRequested || ctx.Err() != nil {
		run.Tasks[index].PodStatus = PodStatusTerminating
		runMu.Unlock()
		return false
	}
	if err != nil || exitCode != 0 {
		run.Tasks[index].Status = TaskStatusFailed
		if task.Kind == TaskKindDataset && (errors.Is(err, manager.ErrDatasetSourceNotFound) || taskLogHasMissingSource(task.LogPath)) {
			run.Tasks[index].Status = TaskStatusMissing
		}
		run.Tasks[index].PodStatus = PodStatusFailed
		if err != nil {
			run.Tasks[index].Error = err.Error()
		} else {
			run.Tasks[index].Error = fmt.Sprintf("job exited with code %d", exitCode)
		}
	} else {
		run.Tasks[index].Status = TaskStatusSucceeded
		run.Tasks[index].PodStatus = PodStatusSucceeded
	}
	run.Tasks[index].ArtifactToken = ""
	saveErr := r.store.SaveRun(run)
	if saveErr != nil {
		run.Tasks[index].ArtifactToken = task.ArtifactToken
	}
	runMu.Unlock()
	if saveErr != nil {
		log.Error().Err(saveErr).Str("run", run.ID).Str("task", task.ID).Msg("Unable to save terminal task state")
	} else if task.ArtifactToken != "" {
		if err := r.store.RemoveArtifact(run.ID, task.ArtifactToken); err != nil {
			log.Warn().Err(err).Str("run", run.ID).Str("task", task.ID).Msg("Unable to remove terminal task artifact")
		}
	}

	return err != nil || exitCode != 0
}

func taskLogHasMissingSource(path string) bool {
	if path == "" {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()

	const maxLogTail = 256 * 1024
	info, err := file.Stat()
	if err != nil {
		return false
	}
	if info.Size() > maxLogTail {
		if _, err := file.Seek(info.Size()-maxLogTail, io.SeekStart); err != nil {
			return false
		}
	}
	logTail, err := io.ReadAll(io.LimitReader(file, maxLogTail))
	if err != nil {
		return false
	}
	logText := string(logTail)
	return strings.Contains(logText, manager.ErrDatasetSourceNotFound.Error()) || strings.Contains(logText, "unexpected HTTP status 404")
}

func mergeTaskAttempt(task *Task, observation PodObservation) bool {
	for index := range task.Attempts {
		if task.Attempts[index].PodName != observation.PodName {
			continue
		}
		return updateTaskAttempt(&task.Attempts[index], observation)
	}

	attempt := TaskAttempt{
		Attempt: len(task.Attempts) + 1,
		PodName: observation.PodName,
	}
	updateTaskAttempt(&attempt, observation)
	task.Attempts = append(task.Attempts, attempt)
	return true
}

func updateTaskAttempt(attempt *TaskAttempt, observation PodObservation) bool {
	changed := false
	if observation.NodeName != "" && attempt.NodeName != observation.NodeName {
		attempt.NodeName = observation.NodeName
		changed = true
	}
	if observation.Status != "" && attempt.Status != observation.Status {
		attempt.Status = observation.Status
		changed = true
	}
	if observation.CreatedAt != nil && !timesEqual(attempt.CreatedAt, observation.CreatedAt) {
		attempt.CreatedAt = observation.CreatedAt
		changed = true
	}
	if observation.StartedAt != nil && !timesEqual(attempt.StartedAt, observation.StartedAt) {
		attempt.StartedAt = observation.StartedAt
		changed = true
	}
	if observation.FinishedAt != nil && !timesEqual(attempt.FinishedAt, observation.FinishedAt) {
		attempt.FinishedAt = observation.FinishedAt
		changed = true
	}
	if observation.ExitCode != nil && (attempt.ExitCode == nil || *attempt.ExitCode != *observation.ExitCode) {
		attempt.ExitCode = observation.ExitCode
		changed = true
	}
	if attempt.Reason != observation.Reason {
		attempt.Reason = observation.Reason
		changed = true
	}
	if attempt.Message != observation.Message {
		attempt.Message = observation.Message
		changed = true
	}
	return changed
}

func timesEqual(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Equal(*right)
}

func (r *Runner) markStageSkipped(run *Run, runMu *sync.Mutex, indexes []int) {
	runMu.Lock()
	defer runMu.Unlock()
	now := time.Now().UTC()
	for _, index := range indexes {
		if run.Tasks[index].Status != TaskStatusPending && run.Tasks[index].Status != TaskStatusChecking {
			continue
		}
		run.Tasks[index].Status = TaskStatusSkipped
		run.Tasks[index].FinishedAt = &now
		run.Tasks[index].Error = "skipped after prior failure"
	}
	_ = r.store.SaveRun(run)
}

func buildStages(tasks []Task) [][]int {
	sizeIndexes := map[string][]int{
		"small":  {},
		"medium": {},
		"large":  {},
	}
	for i, task := range tasks {
		if task.Kind == TaskKindDataset && slices.Contains(initialDatasetSizes, task.Size) {
			sizeIndexes[task.Size] = append(sizeIndexes[task.Size], i)
		}
	}

	ordered := [][]int{}
	for _, size := range initialDatasetSizes {
		if len(sizeIndexes[size]) > 0 {
			ordered = append(ordered, sizeIndexes[size])
		}
	}
	for index := 0; index < len(tasks); {
		task := tasks[index]
		if task.Kind == TaskKindDataset && slices.Contains(initialDatasetSizes, task.Size) {
			index++
			continue
		}
		if task.Kind != TaskKindDataset {
			ordered = append(ordered, []int{index})
			index++
			continue
		}

		stageSize := task.Size
		stage := []int{}
		for index < len(tasks) && tasks[index].Kind == TaskKindDataset && tasks[index].Size == stageSize {
			stage = append(stage, index)
			index++
		}
		ordered = append(ordered, stage)
	}
	return ordered
}

func newRunID() string {
	return time.Now().UTC().Format("20060102-150405-000000000")
}
