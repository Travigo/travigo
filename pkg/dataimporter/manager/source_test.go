package manager

import (
	"archive/zip"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/dataimporter/datasets"
)

func TestStagedFetchRetriesUnavailableServerAndInterruptedBody(t *testing.T) {
	const payload = "the complete feed"
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "partial")
		default:
			w.Header().Set("ETag", `"publisher-tag"`)
			_, _ = io.WriteString(w, payload)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "staged")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	etag, err := fetchStagedSource(server.Client(), req, file, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if etag != `"publisher-tag"` || string(body) != payload || attempts.Load() != 3 {
		t.Fatalf("got ETag %q, body %q and %d requests", etag, body, attempts.Load())
	}
}

func TestNationalRailLoginReturnsErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		token  string
	}{
		{http.StatusOK, `{"token":"publisher-token"}`, "publisher-token"},
		{http.StatusUnauthorized, `{"token":"publisher-token"}`, ""},
		{http.StatusOK, `{}`, ""},
	} {
		t.Run(fmt.Sprintf("%d %s", tc.status, tc.body), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.FormValue("username") != "test-user" || r.FormValue("password") != "test-password" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			token, err := customAuthNationalRailLogin(t.Context(), server.Client(), server.URL, "test-user", "test-password")
			if token != tc.token || (err != nil) != (tc.token == "") {
				t.Fatalf("got token %q, error %v", token, err)
			}
		})
	}
}

func TestInvalidStagedSource(t *testing.T) {
	if !InvalidStagedSource(fmt.Errorf("parse: %w", zip.ErrFormat)) || !InvalidStagedSource(&csv.ParseError{Err: csv.ErrQuote}) || InvalidStagedSource(io.ErrUnexpectedEOF) {
		t.Fatal("distinguish malformed sources from transient reads")
	}
}

func TestPublisherDownloadLink(t *testing.T) {
	file := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("AccountKey") != "" || r.URL.RawQuery != "signature=a%2Bb" {
			t.Error("linked request forwarded credentials or changed the signature")
		}
		_, _ = io.WriteString(w, "feed")
	}))
	defer file.Close()
	link := file.URL + "/schedule.zip?signature=a%2Bb"
	for _, tc := range []struct{ name, body, wantErr string }{
		{"DataMall", fmt.Sprintf(`{"value":[{"Link":%q}]}`, link), ""},
		{"direct", fmt.Sprintf(`{"Link":%q}`, link), ""},
		{"empty", `{"value":[]}`, "value array"},
		{"missing", `{"value":[{}]}`, "configured download link"},
		{"invalid", `{"value":[{"Link":"http://example.org/?secret"}]}`, "HTTPS"},
		{"malformed", `{"value":secret}`, "JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("AccountKey") != "test" || r.Header.Get("Accept") != "application/json" || r.Header.Get("If-None-Match") != "" {
					t.Error("incorrect metadata request headers")
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer metadata.Close()
			feed := &datasets.DataSet{Source: metadata.URL, CustomConfig: map[string]string{"downloadlinkfield": "Link"}}
			req, err := publisherRequest(t.Context(), feed, "old-etag")
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("AccountKey", "test")
			resp, err := publisherResponse(file.Client(), req, feed)
			if resp != nil {
				defer resp.Body.Close()
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "secret") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "feed" {
				t.Fatalf("body=%q err=%v", body, err)
			}
		})
	}
}
