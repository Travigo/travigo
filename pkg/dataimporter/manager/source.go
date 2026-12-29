package manager

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/formats"
	"github.com/travigo/travigo/pkg/dataimporter/formats/cif"
	"github.com/travigo/travigo/pkg/dataimporter/formats/gtfs"
	"github.com/travigo/travigo/pkg/util"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// ErrDatasetSourceNotFound marks a configured dataset source that returned HTTP 404.
var ErrDatasetSourceNotFound = errors.New("dataset source missing (HTTP 404)")

type datasetVersionWithGraphState struct {
	ctdf.DatasetVersion  `bson:",inline"`
	GraphTransferPending string `bson:"departuregraphtransferpending"`
}

func publisherHTTPStatusError(operation string, statusCode int, status string) error {
	if statusCode == http.StatusNotFound {
		return fmt.Errorf("%s: unexpected HTTP status %s: %w", operation, status, ErrDatasetSourceNotFound)
	}
	return fmt.Errorf("%s: unexpected HTTP status %s", operation, status)
}

// A refreshed Network Rail snapshot must bypass the main timetable's
// refresh interval, conditional GET and hash checks in both import paths.
func needsAssociationRefresh(ctx context.Context, dataset *datasets.DataSet, version *ctdf.DatasetVersion) (bool, error) {
	if dataset.Format != datasets.DataSetFormatCIF || dataset.CustomConfig["networkrailassociationsource"] == "" {
		return false, nil
	}
	if version == nil || version.DatasetProvidedVersion == "" {
		return true, nil
	}
	current, err := cif.NetworkRailSnapshotVersion(ctx, *dataset)
	if err != nil {
		return false, err
	}
	return current == "" || current != version.DatasetProvidedVersion, nil
}

func hasPublisherGTFSVersion(dataset *datasets.DataSet) bool {
	return dataset != nil && dataset.Format == datasets.DataSetFormatGTFSSchedule &&
		(dataset.UnpackBundle == "" || dataset.UnpackBundle == datasets.BundleFormatNone)
}

// CanPrepareDatasetSource reports whether smart-mode preflight can stage this source.
func CanPrepareDatasetSource(dataset *datasets.DataSet) bool {
	if dataset == nil || dataset.ImportDestination == datasets.ImportDestinationRealtimeQueue ||
		dataset.ImportDestination == datasets.ImportDestinationSpecificRunner || dataset.Format == datasets.DataSetFormatGTFSRealtime ||
		dataset.Format == datasets.DataSetFormatSiriVM || dataset.Format == datasets.DataSetFormatSiriSX || !isValidUrl(dataset.Source) ||
		(dataset.SourceAuthentication != nil && dataset.SourceAuthentication.Custom != "" && dataset.SourceAuthentication.Custom != "gb-nationalrail-login") {
		return false
	}
	format, err := createDatasetFormat(dataset)
	if err != nil {
		return false
	}
	_, isAPI := format.(formats.APIFormat)
	return !isAPI
}

// PrepareDatasetSource conditionally fetches a remote static source into destination. It never
// records a version: the normal importer remains responsible for publishing a successful import.
func PrepareDatasetSource(ctx context.Context, dataset *datasets.DataSet, forceImport bool, destination *os.File) (bool, string, error) {
	if !CanPrepareDatasetSource(dataset) || destination == nil {
		return false, "", errors.New("dataset source cannot be prepared")
	}
	timeout, attempts := 5*time.Minute, 1
	if dataset.DatasetSize == "large" && dataset.Format == datasets.DataSetFormatGTFSSchedule {
		timeout, attempts = 15*time.Minute, 2
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(attempts)*timeout)
	defer cancel()
	var stored datasetVersionWithGraphState
	err := database.GetCollection("dataset_versions").FindOne(ctx, bson.M{"dataset": dataset.Identifier}).Decode(&stored)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return false, "", fmt.Errorf("load dataset version: %w", err)
	}
	versionFound := err == nil
	version := stored.DatasetVersion
	if versionFound && dataset.Format == datasets.DataSetFormatGTFSSchedule && stored.GraphTransferPending != "" {
		forceImport = true
	}
	if versionFound && !forceImport {
		forceImport, err = needsAssociationRefresh(ctx, dataset, &version)
		if err != nil {
			return false, "", err
		}
	}
	if versionFound && shouldSkipFreshDataset(dataset, &version, forceImport, time.Now()) {
		return false, version.ETag, nil
	}
	var etag string
	if versionFound && !forceImport {
		etag = version.ETag
	}
	req, err := publisherRequest(ctx, dataset, etag)
	if err != nil {
		return false, "", err
	}
	client := &http.Client{Timeout: timeout}
	h := sha256.New()
	var n int64
	var resp *http.Response
	download := func() error {
		var err error
		resp, err = publisherResponse(client, req, dataset)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNotModified:
			if etag == "" {
				return errors.New("unexpected HTTP 304 without conditional request")
			}
			return nil
		case http.StatusOK:
			n, err = io.Copy(io.MultiWriter(destination, h), resp.Body)
			if err != nil {
				return fmt.Errorf("save downloaded file: %w", err)
			}
			return nil
		default:
			return publisherHTTPStatusError("download file", resp.StatusCode, resp.Status)
		}
	}
	for attempt := 1; ; attempt++ {
		err := download()
		if err == nil {
			break
		}
		var networkErr net.Error
		transient := errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &networkErr) || (resp != nil && resp.StatusCode >= 500)
		if attempt >= attempts || ctx.Err() != nil || !transient {
			return false, "", err
		}
		log.Warn().Str("dataset", dataset.Identifier).Err(err).Msg("Retrying interrupted schedule download")
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
		if err := destination.Truncate(0); err != nil {
			return false, "", err
		}
		if _, err := destination.Seek(0, io.SeekStart); err != nil {
			return false, "", err
		}
		h.Reset()
	}
	if resp.StatusCode == http.StatusNotModified {
		return false, etag, nil
	}
	newETag := resp.Header.Get("ETag")
	if versionFound && version.Hash == hex.EncodeToString(h.Sum(nil)) && !forceImport {
		return false, newETag, nil
	}
	if hasPublisherGTFSVersion(dataset) && !dataset.IgnorePublisherVersion {
		provided := gtfs.ReadScheduleFeedVersion(destination, n)
		if !forceImport && versionFound && provided != "" && provided == version.DatasetProvidedVersion {
			return false, newETag, nil
		}
	}
	return true, newETag, nil
}

func safeHTTPError(operation string, err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s: %w", operation, urlErr.Err)
	}
	return fmt.Errorf("%s failed", operation)
}

func publisherRequest(ctx context.Context, dataset *datasets.DataSet, etag string) (*http.Request, error) {
	requestDataset := dataset
	if resourceName := dataset.CustomConfig["ckanlatestresource"]; resourceName != "" {
		resourceURL, err := latestCKANResourceURL(ctx, dataset.Source, resourceName)
		if err != nil {
			return nil, err
		}
		resolved := *dataset
		resolved.Source = resourceURL
		requestDataset = &resolved
	}
	if resourcePrefix := dataset.CustomConfig["luxembourggtfsresourceprefix"]; resourcePrefix != "" {
		resourceURL, err := latestLuxembourgGTFSURL(ctx, dataset.Source, resourcePrefix)
		if err != nil {
			return nil, err
		}
		resolved := *dataset
		resolved.Source = resourceURL
		requestDataset = &resolved
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestDataset.Source, nil)
	if err != nil {
		return nil, safeHTTPError("create publisher request", err)
	}
	// Some providers, including TfL, reject requests without this user agent.
	req.Header.Set("User-Agent", "curl/7.54.1")
	// Dynamic link APIs return a fresh signed URL on every request. Their file
	// ETag belongs to that URL, so it must not be sent to the metadata endpoint.
	if dataset.CustomConfig["downloadlinkfield"] != "" {
		req.Header.Set("Accept", "application/json")
	} else if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if err := applySourceAuthentication(req, requestDataset); err != nil {
		return nil, err
	}
	return req, nil
}

// publisherResponse downloads the publisher response, optionally resolving a
// JSON field containing a short-lived HTTPS link to the actual feed file.
func publisherResponse(client *http.Client, req *http.Request, dataset *datasets.DataSet) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, safeHTTPError("download file", err)
	}
	field := dataset.CustomConfig["downloadlinkfield"]
	if field == "" || resp.StatusCode != http.StatusOK {
		return resp, nil
	}

	var payload map[string]json.RawMessage
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload)
	resp.Body.Close()
	if decodeErr != nil {
		return nil, errors.New("could not decode publisher download-link JSON")
	}
	// LTA DataMall puts the link in the first record of its OData value array.
	if _, ok := payload[field]; !ok && payload["value"] != nil {
		var records []map[string]json.RawMessage
		if err := json.Unmarshal(payload["value"], &records); err != nil || len(records) == 0 {
			return nil, errors.New("publisher download-link response has an empty or invalid value array")
		}
		payload = records[0]
	}
	var link string
	if err := json.Unmarshal(payload[field], &link); err != nil || link == "" {
		return nil, errors.New("publisher response did not contain the configured download link")
	}
	target, err := url.Parse(link)
	if err != nil || target.Scheme != "https" || target.Host == "" || target.User != nil {
		return nil, errors.New("publisher response did not contain a valid HTTPS download link")
	}

	linkedReq, err := http.NewRequestWithContext(req.Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, safeHTTPError("create linked publisher request", err)
	}
	linkedReq.Header.Set("User-Agent", req.UserAgent())
	resp, err = client.Do(linkedReq)
	if err != nil {
		return nil, safeHTTPError("download linked file", err)
	}
	return resp, nil
}

func applySourceAuthentication(req *http.Request, dataset *datasets.DataSet) error {
	if dataset.SourceAuthentication == nil {
		return nil
	}
	for key, secretPath := range dataset.SourceAuthentication.Query {
		value, err := util.GetSecret(secretPath)
		if err != nil {
			return fmt.Errorf("load datasource secret %q: %w", secretPath, err)
		}
		q := req.URL.Query()
		q.Add(key, value)
		req.URL.RawQuery = q.Encode()
	}
	auth := dataset.SourceAuthentication
	for key, value := range auth.HeaderValues {
		req.Header.Set(key, value)
	}
	if auth.Basic.Username != "" && auth.Basic.Password != "" {
		username, err := util.GetSecret(auth.Basic.Username)
		if err != nil {
			return fmt.Errorf("load datasource username secret %q: %w", auth.Basic.Username, err)
		}
		password, err := util.GetSecret(auth.Basic.Password)
		if err != nil {
			return fmt.Errorf("load datasource password secret %q: %w", auth.Basic.Password, err)
		}
		req.SetBasicAuth(username, password)
	}
	for key, secretPath := range auth.Header {
		value, err := util.GetSecret(secretPath)
		if err != nil {
			return fmt.Errorf("load datasource header secret %q: %w", secretPath, err)
		}
		req.Header.Set(key, auth.HeaderPrefix[key]+value)
	}
	if auth.AuthHeader != "" {
		value, err := util.GetSecret(auth.AuthHeader)
		if err != nil {
			return fmt.Errorf("load datasource authorization secret %q: %w", auth.AuthHeader, err)
		}
		req.Header.Set("Authorization", "Bearer "+value)
	}
	if auth.Custom == "gb-nationalrail-login" {
		username, err := util.GetSecret("rail.nationalRail.credentials.username")
		if err != nil {
			return fmt.Errorf("load National Rail username: %w", err)
		}
		password, err := util.GetSecret("rail.nationalRail.credentials.password")
		if err != nil {
			return fmt.Errorf("load National Rail password: %w", err)
		}
		token, err := customAuthNationalRailLogin(req.Context(), http.DefaultClient, "https://opendata.nationalrail.co.uk/authenticate",
			username, password)
		if err != nil {
			return err
		}
		req.Header.Set("X-Auth-Token", token)
	}
	return nil
}

// InvalidSourceExitCode lets Kubernetes avoid replaying identical malformed staged bytes.
const InvalidSourceExitCode = 65

func InvalidStagedSource(err error) bool {
	var parse *csv.ParseError
	return errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum) || errors.Is(err, gtfs.ErrInvalidSchedule) || errors.As(err, &parse)
}

// ImportDatasetWithSourceOverride imports a staged artifact fetched by the internal runner.
// The source URL is fetched without publisher credentials and without following redirects.
func ImportDatasetWithSourceOverride(ctx context.Context, dataset *datasets.DataSet, forceImport bool, skipCleanup bool, sourceURL string) error {
	if !CanPrepareDatasetSource(dataset) || !isValidUrl(sourceURL) {
		return errors.New("invalid dataset or URL for staged source override")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return safeHTTPError("create internal source request", err)
	}
	client := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	file, err := os.CreateTemp(os.TempDir(), "travigo-staged-import-")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	etag, fetchErr := fetchStagedSource(client, req, file, 2*time.Second)
	closeErr := file.Close()
	if fetchErr != nil {
		return fetchErr
	}
	if closeErr != nil {
		return closeErr
	}
	return importDataset(dataset, forceImport, skipCleanup, name, etag)
}

// The runner can be temporarily unavailable while its single pod is replaced.
func fetchStagedSource(client *http.Client, req *http.Request, file *os.File, delay time.Duration) (string, error) {
	for {
		resp, err := client.Do(req)
		if err != nil {
			err = safeHTTPError("fetch internal source override", err)
		} else if resp.StatusCode == http.StatusOK {
			_, err = io.Copy(file, resp.Body)
			resp.Body.Close()
			if err == nil {
				return resp.Header.Get("ETag"), nil
			}
			var diskErr *os.PathError
			if errors.As(err, &diskErr) {
				return "", fmt.Errorf("save internal source override: %w", err)
			}
			if resetErr := file.Truncate(0); resetErr != nil {
				return "", resetErr
			}
			if _, resetErr := file.Seek(0, io.SeekStart); resetErr != nil {
				return "", resetErr
			}
		} else {
			resp.Body.Close()
			err = fmt.Errorf("fetch internal source override: unexpected HTTP status %s", resp.Status)
			if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				return "", err
			}
		}

		timer := time.NewTimer(delay)
		select {
		case <-req.Context().Done():
			timer.Stop()
			return "", fmt.Errorf("fetch internal source override: %w (last attempt: %v)", req.Context().Err(), err)
		case <-timer.C:
		}
		delay = min(2*delay, 15*time.Second)
	}
}

func tempDownloadFile(dataset *datasets.DataSet, etag string) (bool, *os.File, string, error) {
	req, err := publisherRequest(context.Background(), dataset, etag)
	if err != nil {
		return false, nil, "", err
	}

	// Performance Review [Set D] [PR067] [P2] (batch): There is no download deadline, cancellation
	// or byte limit. A slow body can pin a scheduled SIRI/GTFS worker indefinitely
	// and grow its temporary file. Use a shared configured client with dataset-aware
	// transfer budgets, idle/progress limits and capped retry/backoff; retain the
	// existing status/ETag validation and measure download time separately from import.
	client := &http.Client{}
	resp, err := publisherResponse(client, req, dataset)

	if err != nil {
		return false, nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return false, nil, "", nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return false, nil, "", publisherHTTPStatusError("download file", resp.StatusCode, resp.Status)
	}

	tmpFile, err := os.CreateTemp(os.TempDir(), "travigo-data-importer-")
	if err != nil {
		return false, nil, "", fmt.Errorf("create temporary file: %w", err)
	}

	log.Debug().Str("path", tmpFile.Name()).Msg("Data file downloaded")

	if _, err := io.Copy(tmpFile, resp.Body); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return false, nil, "", fmt.Errorf("save downloaded file: %w", err)
	}

	// The caller owns the open file and its temporary path.
	return true, tmpFile, resp.Header.Get("Etag"), nil
}
