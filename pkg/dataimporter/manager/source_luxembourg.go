package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

type luxembourgResource struct {
	Title   string    `json:"title"`
	URL     string    `json:"url"`
	Type    string    `json:"type"`
	Format  string    `json:"format"`
	Created time.Time `json:"created_at"`
}

func latestLuxembourgGTFSURL(ctx context.Context, endpoint, prefix string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host != "data.public.lu" || u.User != nil {
		return "", errors.New("Luxembourg GTFS catalogue source must use https://data.public.lu")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", safeHTTPError("create Luxembourg GTFS catalogue request", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return "", safeHTTPError("fetch Luxembourg GTFS catalogue", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", publisherHTTPStatusError("fetch Luxembourg GTFS catalogue", resp.StatusCode, resp.Status)
	}
	var payload struct {
		Resources []luxembourgResource `json:"resources"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode Luxembourg GTFS catalogue: %w", err)
	}
	return selectLuxembourgGTFSURL(payload.Resources, prefix)
}

func selectLuxembourgGTFSURL(resources []luxembourgResource, prefix string) (string, error) {
	var latest luxembourgResource
	for _, r := range resources {
		if r.Type != "main" || !strings.EqualFold(r.Format, "zip") || !strings.HasPrefix(r.Title, prefix) || r.Created.IsZero() {
			continue
		}
		u, err := url.Parse(r.URL)
		if err != nil || u.Scheme != "https" || u.Host != "download.data.public.lu" || u.User != nil || !strings.EqualFold(path.Ext(u.Path), ".zip") {
			continue
		}
		if latest.URL == "" || r.Created.After(latest.Created) {
			latest = r
		}
	}
	if latest.URL == "" {
		return "", fmt.Errorf("Luxembourg catalogue has no GTFS ZIP with prefix %q", prefix)
	}
	return latest.URL, nil
}
