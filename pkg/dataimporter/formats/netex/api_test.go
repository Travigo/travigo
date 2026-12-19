package netex

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
)

func TestSafeBODSFaresRequestErrorIncludesCauseWithoutLeakingAPIKey(t *testing.T) {
	const key = "private-test-key"
	requestURL := "https://data.bus-data.dft.gov.uk/api/v1/fares/dataset/?api_key=" + url.QueryEscape(key)
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "normal transport error",
			err:  &url.Error{Op: "Get", URL: requestURL, Err: errors.New("context deadline exceeded")},
			want: "context deadline exceeded",
		},
		{
			name: "error text contains request URL",
			err:  &url.Error{Op: "Get", URL: requestURL, Err: errors.New("failed request to " + requestURL)},
			want: "request failed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := safeBODSFaresRequestError(test.err)
			if !strings.Contains(got, test.want) {
				t.Errorf("safeBODSFaresRequestError() = %q, want it to contain %q", got, test.want)
			}
			if strings.Contains(got, key) || strings.Contains(strings.ToLower(got), "api_key") {
				t.Errorf("safeBODSFaresRequestError() leaked request credentials: %q", got)
			}
		})
	}
}

func TestBODSFareFeedRecordFilterScopesFailedFeedCleanup(t *testing.T) {
	filter := bodsFareFeedRecordFilter("bods-fares", "candidate-v2", "bods-feed-feed.1875")
	if filter["datasetid"] != "bods-fares" || filter["fareversionid"] != "candidate-v2" {
		t.Fatalf("fare cleanup filter = %#v, want the candidate fare version", filter)
	}
	sourceIdentifier, ok := filter["sourceidentifier"].(bson.M)
	if !ok || sourceIdentifier["$regex"] != `^bods-feed-feed\.1875:` {
		t.Fatalf("source identifier filter = %#v, want escaped feed namespace prefix", filter["sourceidentifier"])
	}
}

func TestParseNeTExPayloadReportsHTMLResponse(t *testing.T) {
	body := []byte(`<!DOCTYPE html><html><head><title>Problem with the service</title></head><body><h1>Sorry, there is a problem with the service</h1></body></html>`)
	err := (&Fares{}).parseNeTExPayload(body)
	if err == nil || !strings.Contains(err.Error(), "HTML page instead of NeTEx") {
		t.Fatalf("expected an actionable HTML response error, got %v", err)
	}
}

func TestParseNeTExPayloadAcceptsUTF8BOM(t *testing.T) {
	document := []byte("\uFEFF<?xml version=\"1.0\" encoding=\"UTF-8\"?><FareFrame id=\"bom\"/>")
	tests := []struct {
		name string
		body []byte
	}{
		{name: "standalone XML", body: document},
		{name: "ZIP member", body: zippedFareDocument(t, "fares/bom.xml", document)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var format Fares
			if err := format.parseNeTExPayload(test.body); err != nil {
				t.Fatalf("parseNeTExPayload() error = %v", err)
			}
			frames := findNodes(format.root, "FareFrame")
			if len(frames) != 1 || nodeAttr(frames[0], "id") != "bom" {
				t.Fatalf("parsed FareFrames = %#v, want one frame with id bom", frames)
			}
		})
	}
}

func zippedFareDocument(t *testing.T, name string, document []byte) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	member, err := writer.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write(document); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func TestParseNeTExPayloadStreamsXMLArchiveMembers(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, document := range []struct {
		name string
		body string
	}{
		{name: "fares/one.xml", body: `<FareFrame id="one"/>`},
		{name: "fares/two.xml", body: `<FareFrame id="two"/>`},
	} {
		member, err := writer.Create(document.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.Write([]byte(document.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	var format Fares
	if err := format.parseNeTExPayload(archive.Bytes()); err != nil {
		t.Fatalf("parseNeTExPayload() error = %v", err)
	}
	frames := findNodes(format.root, "FareFrame")
	if len(frames) != 2 {
		t.Fatalf("parsed %d FareFrames, want 2", len(frames))
	}
	if nodeAttr(frames[0], "id") != "one" || nodeAttr(frames[1], "id") != "two" {
		t.Fatalf("parsed FareFrame ids = [%q %q], want [one two]", nodeAttr(frames[0], "id"), nodeAttr(frames[1], "id"))
	}
}

func TestParseNeTExPayloadChecksStreamedArchiveMemberChecksum(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, document := range []struct {
		name string
		body string
	}{
		{name: "fares/one.xml", body: `<FareFrame id="one"/>`},
		{name: "fares/two.xml", body: `<FareFrame id="two"/>`},
	} {
		member, err := writer.Create(document.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.Write([]byte(document.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	centralDirectory := bytes.LastIndex(archive.Bytes(), []byte("PK\x01\x02"))
	if centralDirectory < 0 {
		t.Fatal("ZIP archive has no central directory")
	}
	archive.Bytes()[centralDirectory+16] ^= 0x01 // Corrupt the central-directory CRC.

	var format Fares
	if err := format.ParseFile(strings.NewReader(`<FareFrame id="preexisting"/>`)); err != nil {
		t.Fatalf("ParseFile() setup error = %v", err)
	}
	err := format.parseNeTExPayload(archive.Bytes())
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("parseNeTExPayload() error = %v, want a ZIP checksum error", err)
	}
	frames := findNodes(format.root, "FareFrame")
	if format.fareFrameCount != 1 || len(frames) != 1 || nodeAttr(frames[0], "id") != "preexisting" {
		t.Fatalf("failed ZIP parse retained partial state: root=%#v fareFrameCount=%d", format.root, format.fareFrameCount)
	}
}

type fareMetadataResponse string

func (body fareMetadataResponse) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func TestBODSFareManifestMustBeComplete(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  fareMetadataResponse
		valid bool
	}{
		{"complete", `{"count":2,"results":[{"id":1},{"id":"2"}]}`, true},
		{"truncated", `{"count":3,"results":[{"id":1},{"id":2}]}`, false},
		{"duplicate", `{"count":2,"results":[{"id":1},{"id":"1"}]}`, false},
		{"missing", `{"count":1,"results":[{"id":null}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: tc.body}
			entries, err := (&Fares{}).loadFaresMetadata(t.Context(), client, "https://"+bodsFaresAPIHost+"/api/v1/fares/dataset", "test")
			if (err == nil) != tc.valid {
				t.Fatalf("entries %v, error %v", entries, err)
			}
		})
	}
}
