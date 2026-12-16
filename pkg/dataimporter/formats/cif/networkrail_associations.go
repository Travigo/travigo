package cif

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/util"
)

type networkRailAssociationRecord struct {
	TransactionType     string `json:"transaction_type"`
	MainTrainUID        string `json:"main_train_uid"`
	AssocTrainUID       string `json:"assoc_train_uid"`
	StartDate           string `json:"assoc_start_date"`
	EndDate             string `json:"assoc_end_date"`
	Days                string `json:"assoc_days"`
	Category            string `json:"category"`
	DateIndicator       string `json:"date_indicator"`
	Location            string `json:"location"`
	BaseLocationSuffix  string `json:"base_location_suffix"`
	AssocLocationSuffix string `json:"assoc_location_suffix"`
	DiagramType         string `json:"diagram_type"`
	STPIndicator        string `json:"CIF_stp_indicator"`
}

type networkRailScheduleRecord struct {
	Header       networkRailTimetableHeader    `json:"JsonTimetableV1"`
	LegacyHeader networkRailTimetableHeader    `json:"JsonScheduleV1"`
	Association  *networkRailAssociationRecord `json:"JsonAssociationV1"`
}

type networkRailTimetableHeader struct {
	Classification string `json:"classification"`
	Timestamp      int64  `json:"timestamp"`
}

// NetworkRailSnapshotVersion reads only the header during source preflight.
func NetworkRailSnapshotVersion(ctx context.Context, dataset datasets.DataSet) (string, error) {
	_, version, err := readNetworkRailSnapshot(ctx, dataset, true)
	return version, err
}

func readNetworkRailSnapshot(ctx context.Context, dataset datasets.DataSet, headerOnly bool) ([]networkRailAssociationRecord, string, error) {
	source := strings.TrimSpace(dataset.CustomConfig["networkrailassociationsource"])
	if source == "" {
		return nil, "", nil
	}
	usernameSecret := strings.TrimSpace(dataset.CustomConfig["networkrailassociationusername"])
	passwordSecret := strings.TrimSpace(dataset.CustomConfig["networkrailassociationpassword"])
	if usernameSecret == "" || passwordSecret == "" {
		return nil, "", fmt.Errorf("Network Rail association source requires username and password secret paths")
	}
	username, err := util.GetSecret(usernameSecret)
	if err != nil {
		return nil, "", fmt.Errorf("load Network Rail association username: %w", err)
	}
	password, err := util.GetSecret(passwordSecret)
	if err != nil {
		return nil, "", fmt.Errorf("load Network Rail association password: %w", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, "", fmt.Errorf("create Network Rail association request: %w", err)
	}
	request.SetBasicAuth(username, password)
	request.Header.Set("User-Agent", "Travigo schedule importer")

	client := &http.Client{Timeout: 30 * time.Minute}
	response, err := client.Do(request)
	if err != nil {
		return nil, "", fmt.Errorf("download Network Rail association snapshot: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("download Network Rail association snapshot: HTTP %s", response.Status)
	}

	buffered := bufio.NewReader(response.Body)
	var reader io.Reader = buffered
	if magic, err := buffered.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		gzipReader, err := gzip.NewReader(buffered)
		if err != nil {
			return nil, "", fmt.Errorf("open compressed Network Rail association snapshot: %w", err)
		}
		defer gzipReader.Close()
		reader = gzipReader
	}

	decoder := json.NewDecoder(reader)
	var associations []networkRailAssociationRecord
	var first networkRailScheduleRecord
	if err := decoder.Decode(&first); err != nil {
		return nil, "", fmt.Errorf("read Network Rail timetable header: %w", err)
	}
	header := first.Header
	if header.Timestamp == 0 && header.Classification == "" {
		header = first.LegacyHeader
	}
	if header.Timestamp == 0 && header.Classification == "" {
		return nil, "", fmt.Errorf("Network Rail association snapshot has no timetable header")
	}
	version := response.Header.Get("ETag")
	if header.Timestamp != 0 {
		version = strconv.FormatInt(header.Timestamp, 10) + "/" + version
	}
	if headerOnly {
		return nil, version, nil
	}
	for {
		var record networkRailScheduleRecord
		if err := decoder.Decode(&record); err != nil {
			if err == io.EOF {
				break
			}
			return nil, "", fmt.Errorf("parse Network Rail association snapshot: %w", err)
		}
		if record.Association != nil {
			associations = append(associations, *record.Association)
		}
	}
	if len(associations) == 0 {
		return nil, "", fmt.Errorf("Network Rail snapshot contains no associations")
	}
	return associations, version, nil
}

// An overlay may have a narrower date range than its permanent rule. Keep
// dates in the rules; distinguish separate associations at the same UID pair.
type associationKey struct {
	main, associated, location, baseSuffix, assocSuffix, diagram string
}

func applyNetworkRailAssociations(journeys []*ctdf.Journey, associations []networkRailAssociationRecord) (int, int) {
	byUID := make(map[string][]string)
	for _, j := range journeys {
		if j == nil || j.PrimaryIdentifier == "" {
			continue
		}
		j.PreviousJourneyRef, j.NextJourneyRef, j.WorkingAssociations = "", "", nil
		if uid := strings.TrimSpace(j.OtherIdentifiers["TrainUID"]); uid != "" {
			byUID[uid] = append(byUID[uid], j.PrimaryIdentifier)
		}
	}
	for _, refs := range byUID {
		slices.Sort(refs)
	}

	grouped := make(map[associationKey][]ctdf.JourneyAssociationRule)
	invalid := make(map[associationKey]bool)
	var keys []associationKey
	for _, a := range associations {
		key := associationKey{
			main: strings.TrimSpace(a.MainTrainUID), associated: strings.TrimSpace(a.AssocTrainUID),
			location: strings.TrimSpace(a.Location), diagram: strings.TrimSpace(a.DiagramType),
			baseSuffix: strings.TrimSpace(a.BaseLocationSuffix), assocSuffix: strings.TrimSpace(a.AssocLocationSuffix),
		}
		// Diagram type is reserved as T. A truncated cancellation can
		// omit it, but must still suppress the corresponding full record.
		if key.diagram == "" {
			key.diagram = "T"
		}
		if !isCreateAssociation(a.TransactionType) || key.main == key.associated || len(byUID[key.main]) == 0 || len(byUID[key.associated]) == 0 {
			continue
		}
		start, okStart := parseNetworkRailDate(a.StartDate)
		end, okEnd := parseNetworkRailDate(a.EndDate)
		days := strings.TrimSpace(a.Days)
		if !okStart || !okEnd || end.Before(start) || len(days) != 7 || strings.Trim(days, "01") != "" || !strings.Contains(days, "1") {
			// A malformed exception must not silently resurrect a permanent link.
			invalid[key] = true
			continue
		}
		rule := ctdf.JourneyAssociationRule{Availability: cifAvailability(start, end, days)}
		stp := strings.TrimSpace(a.STPIndicator)
		switch stp {
		case "C":
			rule.Priority = 3
		case "O", "N":
			rule.Priority = 2
		case "P", "":
			rule.Priority = 1
		default:
			invalid[key] = true
			continue
		}
		// Only NP identifies a continuation. Retain higher-priority blanks,
		// cancellations and non-NP overlays to suppress superseded links.
		if stp != "C" && strings.TrimSpace(a.Category) == "NP" {
			rule.Continuation = true
			switch strings.TrimSpace(a.DateIndicator) {
			case "N":
				rule.DayOffset = 1
			case "P":
				rule.DayOffset = -1
			case "S", "":
			default:
				rule.Continuation = false
			}
		}
		if _, exists := grouped[key]; !exists {
			keys = append(keys, key)
		}
		grouped[key] = append(grouped[key], rule)
	}

	// Share the list of opposite-side schedules across all variants of a UID.
	// Availability and STP exclusions on each schedule are checked at read time.
	links := make(map[string][]ctdf.JourneyAssociation)
	for _, key := range keys {
		rules := grouped[key]
		if invalid[key] || !slices.ContainsFunc(rules, func(r ctdf.JourneyAssociationRule) bool { return r.Continuation }) {
			continue
		}
		links[key.main] = append(links[key.main], ctdf.JourneyAssociation{Next: true, Location: key.location, JourneyRefs: byUID[key.associated], Rules: rules})
		links[key.associated] = append(links[key.associated], ctdf.JourneyAssociation{Location: key.location, JourneyRefs: byUID[key.main], Rules: rules})
	}
	linked := 0
	for _, j := range journeys {
		if j != nil && j.PrimaryIdentifier != "" {
			j.WorkingAssociations = links[strings.TrimSpace(j.OtherIdentifiers["TrainUID"])]
			if len(j.WorkingAssociations) != 0 {
				linked++
			}
		}
	}
	return linked, len(invalid)
}

func isCreateAssociation(transactionType string) bool {
	return strings.EqualFold(strings.TrimSpace(transactionType), "create") || strings.EqualFold(strings.TrimSpace(transactionType), "n")
}

func parseNetworkRailDate(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	for _, layout := range []string{time.RFC3339, "2006-01-02", "060102"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}
