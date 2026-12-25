package netex

import (
	"context"
	"fmt"
	"io"
	"iter"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

const (
	bodsDownloadWorkers = 2
	bodsDownloadWindow  = 9
)

type fareDownload struct {
	body   *io.SectionReader
	logger zerolog.Logger
	wait   time.Duration
	err    error
}

// Keep the active feed and at most eight successors on disk. A slot belongs
// to the parser until yield returns: streamed ZIP members still use it during
// the database import. Only the network requests run concurrently.
func prefetchBODSFares(ctx context.Context, client *http.Client, source, apiKey string, entries []faresMetadataEntry, datasetID string) iter.Seq2[int, fareDownload] {
	return func(yield func(int, fareDownload) bool) {
		window := min(len(entries), bodsDownloadWindow)
		files := make([]*os.File, window)
		ready := make([]chan fareDownload, window)
		jobs := make(chan int, window)
		for i := range window {
			file, err := os.CreateTemp("", "travigo-bods-*")
			if err != nil {
				yield(0, fareDownload{err: err})
				return
			}
			// Unlink open files where supported so a killed job leaves no archives.
			if err := os.Remove(file.Name()); err != nil {
				defer os.Remove(file.Name())
			}
			defer file.Close()
			files[i] = file
			ready[i] = make(chan fareDownload, 1)
			jobs <- i
		}

		ctx, cancel := context.WithCancel(ctx)
		var workers sync.WaitGroup
		defer func() {
			cancel()
			close(jobs)
			workers.Wait()
		}()
		for range min(window, bodsDownloadWorkers) {
			workers.Go(func() {
				for i := range jobs {
					if ctx.Err() != nil {
						return
					}
					slot := i % window
					entry := entries[i]
					logger := log.With().Str("dataset", datasetID).Str("fare_dataset_id", entry.identifier()).
						Int("fare_dataset_index", i+1).Int("fare_dataset_count", len(entries)).Logger()
					started := time.Now()
					body, err := downloadBODSFare(logger.WithContext(ctx), client, source, apiKey, entry, files[slot])
					if ctx.Err() != nil {
						return
					}
					if err != nil {
						logger.Error().Err(err).Str("stage", "download").Dur("stage_elapsed", time.Since(started)).Msg("BODS fare dataset failed")
					} else {
						logger.Info().Int64("download_bytes", body.Size()).Dur("stage_elapsed", time.Since(started)).Msg("Downloaded BODS fare dataset")
					}
					ready[slot] <- fareDownload{body: body, logger: logger, err: err}
				}
			})
		}
		for i := range entries {
			started := time.Now()
			select {
			case <-ctx.Done():
				return
			case result := <-ready[i%window]:
				result.wait = time.Since(started)
				if !yield(i, result) {
					return
				}
			}
			if i+window < len(entries) {
				jobs <- i + window
			}
		}
	}
}

func downloadBODSFare(ctx context.Context, client *http.Client, source, apiKey string, entry faresMetadataEntry, file *os.File) (*io.SectionReader, error) {
	link := entry.downloadURL()
	if link == "" {
		return nil, fmt.Errorf("BODS fare dataset %s has no downloadable NeTEx URL", entry.identifier())
	}
	resolved, err := resolveBODSFaresURL(source, link)
	if err != nil {
		return nil, fmt.Errorf("BODS fare dataset %s: %w", entry.identifier(), err)
	}
	if err := file.Truncate(0); err != nil {
		return nil, err
	}
	log.Ctx(ctx).Info().Msg("Downloading BODS fare dataset")
	n, err := fetchBODSInto(ctx, client, resolved, apiKey, maximumFaresDownload, func() io.Writer { return io.NewOffsetWriter(file, 0) })
	if err != nil {
		return nil, fmt.Errorf("download BODS fare dataset %s: %w", entry.identifier(), err)
	}
	return io.NewSectionReader(file, 0, n), nil
}
