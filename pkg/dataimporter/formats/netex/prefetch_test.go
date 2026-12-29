package netex

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
)

func fareEntries(count int) []faresMetadataEntry {
	entries := make([]faresMetadataEntry, count)
	for i := range entries {
		entries[i] = faresMetadataEntry{ID: []byte(strconv.Itoa(i)), URL: fmt.Sprintf("/%d", i)}
	}
	return entries
}

func checkFareScratch(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Cleanup(func() {
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Errorf("leftover fare downloads: %v, %v", files, err)
		}
	})
}

func TestFarePrefetchBoundsAndOrder(t *testing.T) {
	checkFareScratch(t)
	synctest.Test(t, func(t *testing.T) {
		entries := fareEntries(2*bodsDownloadWindow + 1)
		var started, active, peak atomic.Int32
		firstStarted := make(chan struct{})
		release := make(chan struct{})
		client := &http.Client{Transport: fareRoundTrip(func(r *http.Request) (*http.Response, error) {
			n := active.Add(1)
			defer active.Add(-1)
			for v := peak.Load(); v < n && !peak.CompareAndSwap(v, n); v = peak.Load() {
			}
			if r.URL.Query().Get("api_key") != "test" {
				t.Error("missing authentication")
			}
			if started.Add(1) == bodsDownloadWindow {
				close(release)
			}
			// Either worker can reach the transport first. Hold slot 1 until
			// slot 0 is active so it cannot drain the window on its own.
			switch r.URL.Path {
			case "/0":
				close(firstStarted)
				<-release
			case "/1":
				<-firstStarted
			}
			return fareMetadataResponse(r.URL.Path).RoundTrip(r)
		})}
		seen := 0
		for index, download := range prefetchBODSFares(t.Context(), client, "https://"+bodsFaresAPIHost, "test", entries, "fixture") {
			synctest.Wait()
			if got, want := int(started.Load()), min(len(entries), seen+bodsDownloadWindow); got != want {
				t.Fatalf("started %d, want %d", got, want)
			}
			if index != seen || download.err != nil {
				t.Fatalf("index=%d seen=%d err=%v", index, seen, download.err)
			}
			b, err := io.ReadAll(download.body)
			if err != nil || string(b) != entries[index].URL {
				t.Fatalf("slot %d: %q %v", index, b, err)
			}
			seen++
		}
		if seen != len(entries) || peak.Load() != 2 {
			t.Fatalf("consumed=%d peak=%d", seen, peak.Load())
		}
	})
}

func TestFarePrefetchRetriesAndIsolatesFailures(t *testing.T) {
	checkFareScratch(t)
	synctest.Test(t, func(t *testing.T) {
		entries := fareEntries(4)
		entries[2].URL = "https://other.example/test"
		attempts := 0
		client := &http.Client{Transport: fareRoundTrip(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/0":
				attempts++
				if attempts == 1 {
					partial := io.MultiReader(strings.NewReader(strings.Repeat("x", 8192)), iotest.ErrReader(io.ErrUnexpectedEOF))
					return &http.Response{StatusCode: 200, Body: io.NopCloser(partial)}, nil
				}
			case "/1":
				return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
			case "/3":
			default:
				t.Errorf("unexpected request: %s", r.URL.Host)
			}
			return fareMetadataResponse("<FareFrame/>").RoundTrip(r)
		})}
		seen := 0
		for i, d := range prefetchBODSFares(t.Context(), client, "https://"+bodsFaresAPIHost, "test", entries, "fixture") {
			seen++
			if i == 1 || i == 2 {
				if d.err == nil || d.body != nil {
					t.Fatal("expected failed download")
				}
				continue
			}
			if d.err != nil || d.body.Size() != int64(len("<FareFrame/>")) {
				t.Fatalf("download %d: %+v", i, d)
			}
			if err := (&Fares{}).parseNeTExPayload(d.body); err != nil {
				t.Fatal(err)
			}
		}
		if seen != len(entries) || attempts != 2 {
			t.Fatalf("seen=%d attempts=%d", seen, attempts)
		}
	})
}

func TestFarePrefetchStopsOnEarlyReturn(t *testing.T) {
	checkFareScratch(t)
	synctest.Test(t, func(t *testing.T) {
		blocked := make(chan struct{})
		stopped := make(chan struct{})
		client := &http.Client{Transport: fareRoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/1" {
				close(blocked)
				<-r.Context().Done()
				close(stopped)
				return nil, context.Canceled
			}
			if r.URL.Path == "/0" {
				<-blocked
			}
			return fareMetadataResponse("test").RoundTrip(r)
		})}
		for range prefetchBODSFares(t.Context(), client, "https://"+bodsFaresAPIHost, "test", fareEntries(20), "fixture") {
			break
		}
		select {
		case <-stopped:
		default:
			t.Fatal("worker outlived importer")
		}
	})
}
