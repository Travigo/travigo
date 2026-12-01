package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type ckanPackageResponse struct {
	Success bool `json:"success"`
	Result  struct {
		Resources []struct {
			Name         string `json:"name"`
			URL          string `json:"url"`
			Created      string `json:"created"`
			LastModified string `json:"last_modified"`
		} `json:"resources"`
	} `json:"result"`
}

// latestCKANResourceURL resolves a named resource from a CKAN package response.
// It is used for catalogs that publish each monthly file as a new resource.
func latestCKANResourceURL(ctx context.Context, packageURL, resourceName string) (string, error) {
	endpoint, err := url.Parse(packageURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" {
		return "", errors.New("CKAN package source must be an HTTPS URL")
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, packageURL, nil)
	if err != nil {
		return "", fmt.Errorf("create CKAN package request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "travigo-data-importer")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return "", safeHTTPError("resolve latest CKAN resource", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", publisherHTTPStatusError("resolve latest CKAN resource", resp.StatusCode, resp.Status)
	}

	var payload ckanPackageResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode CKAN package response: %w", err)
	}
	if !payload.Success {
		return "", errors.New("CKAN package lookup was unsuccessful")
	}

	var selectedURL string
	var selectedTime time.Time
	for _, resource := range payload.Result.Resources {
		if !strings.EqualFold(strings.TrimSpace(resource.Name), strings.TrimSpace(resourceName)) {
			continue
		}
		candidate, err := url.Parse(strings.TrimSpace(resource.URL))
		if err != nil {
			continue
		}
		candidate = endpoint.ResolveReference(candidate)
		if candidate.Scheme != "https" || !strings.EqualFold(candidate.Hostname(), endpoint.Hostname()) {
			continue
		}
		resourceTime := parseCKANResourceTime(resource.Created)
		if resourceTime.IsZero() {
			resourceTime = parseCKANResourceTime(resource.LastModified)
		}
		if selectedURL == "" || resourceTime.After(selectedTime) {
			selectedURL = candidate.String()
			selectedTime = resourceTime
		}
	}
	if selectedURL == "" {
		return "", fmt.Errorf("CKAN package has no HTTPS resource named %q", resourceName)
	}
	return selectedURL, nil
}

func parseCKANResourceTime(value string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}
