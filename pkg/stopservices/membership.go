package stopservices

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	maxTransferMembershipQueryRefs        = 1024
	maxTransferMembershipQueryBytes       = 1 << 20
	maxTransferMembershipSingleQueryBytes = 8 << 20
	maxTransferMembershipDeltaCandidates  = 50000
	maxTransferMembershipDeltaBytes       = 8 << 20
)

// TransferMembershipView pins the current static stop-service generations
// without materializing every stop reference in memory. It is intended for
// callers that need to check membership a bounded batch at a time.
type TransferMembershipView struct {
	Generations map[string]string
	Active      bool
	Current     bool
	Revision    int64

	state   stateDocument
	clauses bson.A
}

// CurrentTransferMembershipView returns a stable view of the active static
// generations. Active is false only when the published membership set is
// empty, which means callers should disable the static membership filter.
func CurrentTransferMembershipView(ctx context.Context, db *mongo.Database) (*TransferMembershipView, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return nil, errors.New("stop-service database is nil")
	}
	state, err := readState(ctx, db)
	if err != nil {
		if errors.Is(err, ErrUnbuilt) {
			return &TransferMembershipView{Generations: map[string]string{}}, nil
		}
		return nil, fmt.Errorf("read stop-service publication state: %w", err)
	}
	view := &TransferMembershipView{
		Generations: make(map[string]string, len(state.Sources)),
		Revision:    state.EventRevision,
		state:       state,
	}
	for _, source := range state.Sources {
		if source.Dataset == "" || source.Generation == "" || excluded(source.Dataset) {
			continue
		}
		view.Generations[source.Dataset] = source.Generation
	}
	view.clauses = currentGenerationClauses(state)
	if !stateIsCurrent(state) {
		return view, nil
	}
	view.Active, err = hasCurrentMembership(ctx, db, state)
	if err != nil {
		return nil, err
	}
	view.Current = true
	return view, nil
}

// TransferMembershipRefsPresent checks only the supplied stop references
// against a pinned view. The result is bounded by len(refs), regardless of the
// size of the published membership set.
func TransferMembershipRefsPresent(ctx context.Context, db *mongo.Database, view *TransferMembershipView, refs []string) (map[string]bool, error) {
	if view == nil {
		return nil, errors.New("stop-service membership view is nil")
	}
	present := make(map[string]bool)
	if db == nil {
		return nil, errors.New("stop-service database is nil")
	}
	refs = uniqueMembershipRefs(refs)
	if len(refs) == 0 || len(view.clauses) == 0 {
		return present, nil
	}
	for start := 0; start < len(refs); {
		refBytes := len(refs[start]) + 16
		if refBytes > maxTransferMembershipSingleQueryBytes {
			return nil, errors.New("stop-service reference exceeds the single-query size limit")
		}
		if refBytes > maxTransferMembershipQueryBytes {
			batch, err := transferMembershipRefsPresentBatch(ctx, db, view, refs[start:start+1])
			if err != nil {
				return nil, err
			}
			for ref := range batch {
				present[ref] = true
			}
			start++
			continue
		}
		end := start
		queryBytes := 0
		for end < len(refs) && end-start < maxTransferMembershipQueryRefs {
			refBytes := len(refs[end]) + 16
			if refBytes > maxTransferMembershipQueryBytes {
				break
			}
			if end > start && queryBytes+refBytes > maxTransferMembershipQueryBytes {
				break
			}
			queryBytes += refBytes
			end++
		}
		batch, err := transferMembershipRefsPresentBatch(ctx, db, view, refs[start:end])
		if err != nil {
			return nil, err
		}
		for ref := range batch {
			present[ref] = true
		}
		start = end
	}
	return present, nil
}

func transferMembershipRefsPresentBatch(ctx context.Context, db *mongo.Database, view *TransferMembershipView, refs []string) (map[string]bool, error) {
	present := make(map[string]bool, len(refs))
	cur, err := db.Collection(RefsCollectionName).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"$and": bson.A{
			bson.M{"stopref": bson.M{"$in": refs}},
			bson.M{"$or": view.clauses},
		}}}},
		{{Key: "$group", Value: bson.M{"_id": "$stopref"}}},
	}, options.Aggregate().SetBatchSize(256))
	if err != nil {
		return nil, fmt.Errorf("check batched stop-service membership: %w", err)
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var row struct {
			StopRef string `bson:"_id"`
		}
		if err := cur.Decode(&row); err != nil {
			return nil, fmt.Errorf("decode batched stop-service membership: %w", err)
		}
		if row.StopRef != "" {
			present[row.StopRef] = true
		}
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("iterate batched stop-service membership: %w", err)
	}
	return present, nil
}

// ConfirmTransferMembershipView rejects a build if its pinned membership
// generations stopped being current while the caller was working.
func ConfirmTransferMembershipView(ctx context.Context, db *mongo.Database, view *TransferMembershipView) error {
	if view == nil || db == nil {
		return errors.New("stop-service membership view and database are required")
	}
	if err := confirmMembershipSnapshot(ctx, db, view.state); err != nil {
		return err
	}
	current, err := readState(ctx, db)
	if err != nil {
		return err
	}
	if !sameMembershipGenerations(current, view.Generations) {
		return ErrSourceChanged
	}
	return nil
}

// TransferMembershipChanges computes net global membership changes by
// streaming the old and new generation references. It retains at most
// maxChangedRefs actual changes in memory; overflow asks the caller to use a
// full rebuild instead of constructing an unbounded delta.
func TransferMembershipChanges(ctx context.Context, db *mongo.Database, view *TransferMembershipView, previous map[string]string, maxChangedRefs int) (map[string]bool, bool, error) {
	if db == nil || view == nil {
		return nil, false, errors.New("stop-service membership view and database are required")
	}
	if previous == nil {
		return nil, true, nil
	}
	if maxChangedRefs <= 0 {
		maxChangedRefs = 20000
	}
	before := stateDocument{Sources: make(map[string]datasetSourceState, len(previous))}
	changedDatasets := make(map[string]struct{})
	for dataset, generation := range view.Generations {
		if previous[dataset] != generation {
			changedDatasets[dataset] = struct{}{}
		}
	}
	for dataset, generation := range previous {
		if generation != "" && view.Generations[dataset] != generation {
			changedDatasets[dataset] = struct{}{}
		}
		if dataset != "" && generation != "" && !excluded(dataset) {
			before.Sources[sourceKey(dataset)] = datasetSourceState{Dataset: dataset, Generation: generation}
		}
	}

	changes := make(map[string]bool)
	changesBytes := 0
	usedOldGenerations := make(map[string]string)
	candidateBatch := make([]string, 0, 512)
	candidateBatchBytes := 0
	candidateCount := 0
	flush := func() (bool, error) {
		if len(candidateBatch) == 0 {
			return false, nil
		}
		candidates := make(map[string]struct{}, len(candidateBatch))
		for _, ref := range candidateBatch {
			candidates[ref] = struct{}{}
		}
		_, nowPresence, err := currentPresence(ctx, db, view.state, candidates)
		if err != nil {
			return false, err
		}
		_, beforePresence, err := currentPresence(ctx, db, before, candidates)
		if err != nil {
			return false, err
		}
		for ref, wasPresent := range beforePresence {
			if nowPresence[ref] != wasPresent {
				if _, exists := changes[ref]; !exists {
					changesBytes += len(ref) + 16
				}
				changes[ref] = nowPresence[ref]
				if len(changes) > maxChangedRefs || changesBytes > maxTransferMembershipDeltaBytes {
					return true, nil
				}
			}
		}
		clear(candidateBatch)
		candidateBatch = candidateBatch[:0]
		candidateBatchBytes = 0
		return false, nil
	}
	queueCandidate := func(ref string) (bool, error) {
		refBytes := len(ref) + 16
		if refBytes > maxTransferMembershipQueryBytes {
			return true, nil
		}
		if len(candidateBatch) > 0 && (len(candidateBatch) >= cap(candidateBatch) || candidateBatchBytes+refBytes > maxTransferMembershipQueryBytes) {
			overflow, err := flush()
			if err != nil || overflow {
				return overflow, err
			}
		}
		candidateBatch = append(candidateBatch, ref)
		candidateBatchBytes += refBytes
		if len(candidateBatch) >= cap(candidateBatch) || candidateBatchBytes >= maxTransferMembershipQueryBytes {
			return flush()
		}
		return false, nil
	}

	for dataset := range changedDatasets {
		oldGeneration := previous[dataset]
		newGeneration := view.Generations[dataset]
		if oldGeneration != "" && !generationIsProtected(view.state, dataset, oldGeneration) {
			return nil, true, nil
		}
		if oldGeneration != "" {
			usedOldGenerations[dataset] = oldGeneration
		}
		oldStream, err := openGenerationStopRefStream(ctx, db, dataset, oldGeneration)
		if err != nil {
			return nil, false, err
		}
		newStream, err := openGenerationStopRefStream(ctx, db, dataset, newGeneration)
		if err != nil {
			_ = closeGenerationStreams(ctx, oldStream)
			return nil, false, err
		}
		oldRef, oldOK, err := oldStream.Next(ctx)
		if err != nil {
			closeGenerationStreams(ctx, oldStream, newStream)
			return nil, false, err
		}
		newRef, newOK, err := newStream.Next(ctx)
		if err != nil {
			closeGenerationStreams(ctx, oldStream, newStream)
			return nil, false, err
		}
		for oldOK || newOK {
			switch {
			case oldOK && (!newOK || oldRef < newRef):
				overflow, queueErr := queueCandidate(oldRef)
				if queueErr != nil {
					closeGenerationStreams(ctx, oldStream, newStream)
					return nil, false, queueErr
				}
				if overflow {
					closeGenerationStreams(ctx, oldStream, newStream)
					return nil, true, nil
				}
				candidateCount++
				oldRef, oldOK, err = oldStream.Next(ctx)
			case newOK && (!oldOK || newRef < oldRef):
				overflow, queueErr := queueCandidate(newRef)
				if queueErr != nil {
					closeGenerationStreams(ctx, oldStream, newStream)
					return nil, false, queueErr
				}
				if overflow {
					closeGenerationStreams(ctx, oldStream, newStream)
					return nil, true, nil
				}
				candidateCount++
				newRef, newOK, err = newStream.Next(ctx)
			default:
				oldRef, oldOK, err = oldStream.Next(ctx)
				if err == nil {
					newRef, newOK, err = newStream.Next(ctx)
				}
			}
			if err != nil {
				closeGenerationStreams(ctx, oldStream, newStream)
				return nil, false, err
			}
			if candidateCount > maxTransferMembershipDeltaCandidates {
				closeGenerationStreams(ctx, oldStream, newStream)
				return nil, true, nil
			}
		}
		if err := closeGenerationStreams(ctx, oldStream, newStream); err != nil {
			return nil, false, err
		}
	}
	if overflow, err := flush(); err != nil {
		return nil, false, err
	} else if overflow {
		return nil, true, nil
	}
	after, err := readState(ctx, db)
	if err != nil {
		return nil, false, err
	}
	if !stateIsCurrent(after) || after.EventRevision != view.Revision || !sameMembershipGenerations(after, view.Generations) {
		return nil, false, ErrSourceChanged
	}
	for dataset, generation := range usedOldGenerations {
		if !generationIsProtected(after, dataset, generation) {
			return nil, true, nil
		}
	}
	return changes, false, nil
}

func sameMembershipGenerations(state stateDocument, expected map[string]string) bool {
	count := 0
	for _, source := range state.Sources {
		if source.Dataset == "" || source.Generation == "" || excluded(source.Dataset) {
			continue
		}
		count++
		if expected[source.Dataset] != source.Generation {
			return false
		}
	}
	return count == len(expected)
}

type generationStopRefStream struct {
	cursor *mongo.Cursor
	last   string
}

func openGenerationStopRefStream(ctx context.Context, db *mongo.Database, dataset, generation string) (*generationStopRefStream, error) {
	if dataset == "" || generation == "" {
		return nil, nil
	}
	cursor, err := db.Collection(RefsCollectionName).Find(ctx, bson.M{"dataset": dataset, "generation": generation}, options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "stopref", Value: 1}}).
		SetSort(bson.D{{Key: "stopref", Value: 1}}).
		SetHint("dataset_generation_stop_service_unique").
		SetBatchSize(512))
	if err != nil {
		return nil, err
	}
	return &generationStopRefStream{cursor: cursor}, nil
}

func (s *generationStopRefStream) Next(ctx context.Context) (string, bool, error) {
	if s == nil || s.cursor == nil {
		return "", false, nil
	}
	for s.cursor.Next(ctx) {
		var row struct {
			StopRef string `bson:"stopref"`
		}
		if err := s.cursor.Decode(&row); err != nil {
			return "", false, err
		}
		if row.StopRef != "" && row.StopRef != s.last {
			s.last = row.StopRef
			return row.StopRef, true, nil
		}
	}
	return "", false, s.cursor.Err()
}

func closeGenerationStreams(ctx context.Context, streams ...*generationStopRefStream) error {
	var result error
	for _, stream := range streams {
		if stream != nil && stream.cursor != nil {
			result = errors.Join(result, stream.cursor.Close(ctx))
		}
	}
	return result
}

func uniqueMembershipRefs(refs []string) []string {
	seen := make(map[string]struct{}, len(refs))
	unique := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		if _, exists := seen[ref]; exists {
			continue
		}
		seen[ref] = struct{}{}
		unique = append(unique, ref)
	}
	return unique
}

// TransferMembership returns the current static stop membership snapshot.
// When previous is non-nil, refs is nil unless an old generation needed for a
// delta has disappeared; changedRefs then contains only membership candidates
// whose global presence changed, with the value indicating current presence.
// membershipActive distinguishes a genuinely empty membership set from a
// disabled filter. The returned maps are tied to revision.
func TransferMembership(ctx context.Context, db *mongo.Database, previous map[string]string) (
	refs map[string]struct{}, generations map[string]string, changedRefs map[string]bool,
	membershipActive bool, revision int64, err error,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return nil, nil, nil, false, 0, errors.New("stop-service database is nil")
	}
	state, err := readState(ctx, db)
	if err != nil {
		return nil, nil, nil, false, 0, fmt.Errorf("read stop-service publication state: %w", err)
	}
	revision = state.EventRevision
	if !stateIsCurrent(state) {
		return nil, nil, nil, false, revision, ErrSourceChanged
	}
	generations = make(map[string]string, len(state.Sources))
	for _, source := range state.Sources {
		if source.Dataset == "" || excluded(source.Dataset) {
			continue
		}
		generations[source.Dataset] = source.Generation
	}

	// A first transfer needs the full set. Thereafter only references from
	// datasets whose generations changed need to be considered.
	if previous == nil {
		refs, err = scanCurrentMembership(ctx, db, state)
		if err != nil {
			return nil, nil, nil, false, revision, err
		}
		membershipActive = len(refs) != 0
		if err := confirmMembershipSnapshot(ctx, db, state); err != nil {
			return nil, nil, nil, false, revision, err
		}
		return refs, generations, map[string]bool{}, membershipActive, revision, nil
	}

	changedDatasets := make(map[string]struct{})
	for dataset, generation := range generations {
		if previous[dataset] != generation {
			changedDatasets[dataset] = struct{}{}
		}
	}
	for dataset, generation := range previous {
		if generation != "" && generations[dataset] != generation {
			changedDatasets[dataset] = struct{}{}
		}
	}
	candidates := make(map[string]struct{})
	usedOldGenerations := make(map[string]string)
	for dataset := range changedDatasets {
		var oldRefs map[string]struct{}
		if old := previous[dataset]; old != "" {
			if !generationIsProtected(state, dataset, old) {
				refs, err = scanCurrentMembership(ctx, db, state)
				if err != nil {
					return nil, nil, nil, false, revision, err
				}
				membershipActive = len(refs) != 0
				if err := confirmMembershipSnapshot(ctx, db, state); err != nil {
					return nil, nil, nil, false, revision, err
				}
				return refs, generations, map[string]bool{}, membershipActive, revision, nil
			}
			usedOldGenerations[dataset] = old
			var queryErr error
			oldRefs, queryErr = generationMembership(ctx, db, dataset, old)
			if queryErr != nil {
				return nil, nil, nil, false, revision, queryErr
			}
		}
		var newRefs map[string]struct{}
		if current := generations[dataset]; current != "" {
			var queryErr error
			newRefs, queryErr = generationMembership(ctx, db, dataset, current)
			if queryErr != nil {
				return nil, nil, nil, false, revision, queryErr
			}
		}
		for ref := range oldRefs {
			if _, remains := newRefs[ref]; !remains {
				candidates[ref] = struct{}{}
			}
		}
		for ref := range newRefs {
			if _, existed := oldRefs[ref]; !existed {
				candidates[ref] = struct{}{}
			}
		}
	}

	changedRefs = make(map[string]bool)
	if len(candidates) > 0 {
		_, changedRefs, err = currentPresence(ctx, db, state, candidates)
		if err != nil {
			return nil, nil, nil, false, revision, err
		}
		beforeState := stateDocument{Sources: make(map[string]datasetSourceState, len(previous))}
		for dataset, generation := range previous {
			if dataset == "" || generation == "" || excluded(dataset) {
				continue
			}
			beforeState.Sources[sourceKey(dataset)] = datasetSourceState{Dataset: dataset, Generation: generation}
		}
		_, beforePresence, queryErr := currentPresence(ctx, db, beforeState, candidates)
		if queryErr != nil {
			return nil, nil, nil, false, revision, queryErr
		}
		for ref, wasPresent := range beforePresence {
			if changedRefs[ref] == wasPresent {
				delete(changedRefs, ref)
			}
		}
	}
	membershipActive, err = hasCurrentMembership(ctx, db, state)
	if err != nil {
		return nil, nil, nil, false, revision, err
	}
	if err := confirmMembershipSnapshot(ctx, db, state, usedOldGenerations); err != nil {
		return nil, nil, nil, false, revision, err
	}
	return nil, generations, changedRefs, membershipActive, revision, nil
}

func scanCurrentMembership(ctx context.Context, db *mongo.Database, state stateDocument) (map[string]struct{}, error) {
	clauses := currentGenerationClauses(state)
	refs := make(map[string]struct{})
	if len(clauses) == 0 {
		return refs, nil
	}
	cur, err := db.Collection(RefsCollectionName).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"$or": clauses}}},
		{{Key: "$group", Value: bson.M{"_id": "$stopref"}}},
	}, options.Aggregate().SetAllowDiskUse(true).SetBatchSize(10000))
	if err != nil {
		return nil, fmt.Errorf("aggregate current stop-service membership: %w", err)
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var row struct {
			Ref string `bson:"_id"`
		}
		if err := cur.Decode(&row); err != nil {
			return nil, fmt.Errorf("decode current stop-service membership: %w", err)
		}
		if row.Ref != "" {
			refs[row.Ref] = struct{}{}
		}
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("iterate current stop-service membership: %w", err)
	}
	return refs, nil
}

func currentGenerationClauses(state stateDocument) bson.A {
	clauses := make(bson.A, 0, len(state.Sources))
	for _, source := range state.Sources {
		if source.Dataset != "" && source.Generation != "" && !excluded(source.Dataset) {
			clauses = append(clauses, bson.M{"dataset": source.Dataset, "generation": source.Generation})
		}
	}
	return clauses
}

func generationIsProtected(state stateDocument, dataset, generation string) bool {
	key := sourceKey(dataset)
	if source, ok := state.Sources[key]; ok && source.Dataset == dataset && source.Generation == generation {
		return true
	}
	for _, retired := range state.Retired {
		if retired.Dataset == dataset && retired.Generation == generation {
			return retired.RetiredAt.After(time.Now().UTC().Add(-GenerationGrace))
		}
	}
	return false
}

func generationMembership(ctx context.Context, db *mongo.Database, dataset, generation string) (map[string]struct{}, error) {
	cur, err := db.Collection(RefsCollectionName).Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"dataset": dataset, "generation": generation}}},
		{{Key: "$group", Value: bson.M{"_id": "$stopref"}}},
	}, options.Aggregate().SetAllowDiskUse(true).SetBatchSize(10000))
	if err != nil {
		return nil, fmt.Errorf("query stop-service membership for %q/%q: %w", dataset, generation, err)
	}
	refs := make(map[string]struct{})
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var row struct {
			Ref string `bson:"_id"`
		}
		if err := cur.Decode(&row); err != nil {
			return nil, fmt.Errorf("decode stop-service membership for %q/%q: %w", dataset, generation, err)
		}
		if row.Ref != "" {
			refs[row.Ref] = struct{}{}
		}
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("iterate stop-service membership for %q/%q: %w", dataset, generation, err)
	}
	return refs, nil
}

func currentPresence(ctx context.Context, db *mongo.Database, state stateDocument, candidates map[string]struct{}) (bool, map[string]bool, error) {
	changed := make(map[string]bool, len(candidates))
	for ref := range candidates {
		changed[ref] = false
	}
	refs := make([]string, 0, len(candidates))
	for ref := range candidates {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	clauses := currentGenerationClauses(state)
	if len(clauses) == 0 || len(refs) == 0 {
		return false, changed, nil
	}
	for start := 0; start < len(refs); start += DefaultBatchSize {
		end := min(start+DefaultBatchSize, len(refs))
		cur, err := db.Collection(RefsCollectionName).Aggregate(ctx, mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"stopref": bson.M{"$in": refs[start:end]}, "$or": clauses}}},
			{{Key: "$group", Value: bson.M{"_id": "$stopref"}}},
		}, options.Aggregate().SetAllowDiskUse(true).SetBatchSize(10000))
		if err != nil {
			return false, nil, fmt.Errorf("query current stop-service membership candidates: %w", err)
		}
		for cur.Next(ctx) {
			var row struct {
				Ref string `bson:"_id"`
			}
			if err := cur.Decode(&row); err != nil {
				cur.Close(ctx)
				return false, nil, fmt.Errorf("decode current stop-service membership candidate: %w", err)
			}
			if _, ok := changed[row.Ref]; ok {
				changed[row.Ref] = true
			}
		}
		if err := cur.Err(); err != nil {
			cur.Close(ctx)
			return false, nil, fmt.Errorf("iterate current stop-service membership candidates: %w", err)
		}
		if err := cur.Close(ctx); err != nil {
			return false, nil, fmt.Errorf("close current stop-service membership candidates: %w", err)
		}
	}
	return true, changed, nil
}

func hasCurrentMembership(ctx context.Context, db *mongo.Database, state stateDocument) (bool, error) {
	clauses := currentGenerationClauses(state)
	if len(clauses) == 0 {
		return false, nil
	}
	err := db.Collection(RefsCollectionName).FindOne(ctx, bson.M{"$or": clauses}, options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 0}, {Key: "stopref", Value: 1}})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check current stop-service membership: %w", err)
	}
	return true, nil
}

func confirmMembershipSnapshot(ctx context.Context, db *mongo.Database, before stateDocument, oldGenerations ...map[string]string) error {
	after, err := readState(ctx, db)
	if err != nil {
		return fmt.Errorf("recheck stop-service publication state: %w", err)
	}
	if !stateIsCurrent(after) || after.EventRevision != before.EventRevision {
		return ErrSourceChanged
	}
	for _, generations := range oldGenerations {
		for dataset, generation := range generations {
			if !generationIsProtected(after, dataset, generation) {
				return ErrSourceChanged
			}
		}
	}
	return nil
}
