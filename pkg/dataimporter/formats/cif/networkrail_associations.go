package cif

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/util"
)

type networkRailAssociationRecord struct {
	TransactionType string `json:"transaction_type"`
	MainTrainUID    string `json:"main_train_uid"`
	AssocTrainUID   string `json:"assoc_train_uid"`
	StartDate       string `json:"assoc_start_date"`
	EndDate         string `json:"assoc_end_date"`
	Days            string `json:"assoc_days"`
	Category        string `json:"category"`
	DateIndicator   string `json:"date_indicator"`
	STPIndicator    string `json:"CIF_stp_indicator"`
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

type journeyDateRange struct {
	start time.Time
	end   time.Time
}

type journeyAssociationValidity struct {
	start      time.Time
	end        time.Time
	weekdays   uint8
	exclusions []journeyDateRange
	valid      bool
	runs       int
}

type journeyRefAssignment struct {
	ref       string
	complete  bool
	ambiguous bool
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

type associationPair struct{ main, associated string }

type associationRule struct {
	start, end time.Time
	weekdays   uint8
	priority   int
	category   string
	offset     int
}

// Association dates refer to the main train's service day. A cancellation or
// blank overlay can suppress a permanent link even when both trains still run.
func effectiveAssociation(rules []associationRule, date time.Time) (string, int) {
	var chosen associationRule
	for _, rule := range rules {
		if rule.priority < chosen.priority || date.Before(rule.start) || date.After(rule.end) ||
			rule.weekdays&(1<<((int(date.Weekday())+6)%7)) == 0 {
			continue
		}
		if rule.priority == chosen.priority && (rule.category != chosen.category || rule.offset != chosen.offset) {
			chosen.category = ""
			continue
		}
		chosen = rule
	}
	return chosen.category, chosen.offset
}

func applyNetworkRailAssociations(journeys []*ctdf.Journey, associations []networkRailAssociationRecord) (int, int) {
	byUID := make(map[string][]*ctdf.Journey)
	for _, journey := range journeys {
		if journey == nil || journey.PrimaryIdentifier == "" {
			continue
		}
		journey.PreviousJourneyRef, journey.NextJourneyRef = "", ""
		if uid := strings.TrimSpace(journey.OtherIdentifiers["TrainUID"]); uid != "" {
			byUID[uid] = append(byUID[uid], journey)
		}
	}
	grouped := make(map[associationPair][]associationRule)
	invalid := make(map[associationPair]bool)
	for _, a := range associations {
		pair := associationPair{strings.TrimSpace(a.MainTrainUID), strings.TrimSpace(a.AssocTrainUID)}
		if !isCreateAssociation(a.TransactionType) || pair.main == pair.associated || len(byUID[pair.main]) == 0 || len(byUID[pair.associated]) == 0 {
			continue
		}
		start, okStart := parseNetworkRailDate(a.StartDate)
		end, okEnd := parseNetworkRailDate(a.EndDate)
		days, okDays := networkRailWeekdays(a.Days)
		if !okStart || !okEnd || end.Before(start) || !okDays {
			// A malformed exception must not silently resurrect a permanent link.
			invalid[pair] = true
			continue
		}
		rule := associationRule{start: start, end: end, weekdays: days, category: strings.TrimSpace(a.Category), offset: associationDateOffset(a.DateIndicator)}
		switch strings.TrimSpace(a.STPIndicator) {
		case "C":
			rule.priority, rule.category = 3, ""
		case "O", "N":
			rule.priority = 2
		case "P", "":
			rule.priority = 1
		default:
			continue
		}
		grouped[pair] = append(grouped[pair], rule)
	}

	calendars := make(map[*ctdf.Journey]journeyAssociationValidity)
	calendar := func(j *ctdf.Journey) journeyAssociationValidity {
		if v, ok := calendars[j]; ok {
			return v
		}
		v := journeyCIFValidity(j)
		if v.valid {
			for date := v.start; !date.After(v.end); date = date.Add(24 * time.Hour) {
				if journeyRunsOnDate(v, date) {
					v.runs++
				}
			}
		}
		calendars[j] = v
		return v
	}
	next, previous := map[string]journeyRefAssignment{}, map[string]journeyRefAssignment{}
	for pair, rules := range grouped {
		if invalid[pair] {
			continue
		}
		for _, base := range byUID[pair.main] {
			b := calendar(base)
			if b.runs == 0 {
				continue
			}
			for _, assoc := range byUID[pair.associated] {
				a := calendar(assoc)
				if a.runs == 0 || a.start.After(b.end.Add(24*time.Hour)) || b.start.After(a.end.Add(24*time.Hour)) {
					continue
				}
				var forward, reverse int
				var offset int
				mixedOffsets := false
				for date := b.start; !date.After(b.end); date = date.Add(24 * time.Hour) {
					if !journeyRunsOnDate(b, date) {
						continue
					}
					category, shift := effectiveAssociation(rules, date)
					if (category != "NP" && category != "PN") || !journeyRunsOnDate(a, date.Add(time.Duration(shift)*24*time.Hour)) {
						continue
					}
					if forward+reverse > 0 && offset != shift {
						mixedOffsets = true
					}
					offset = shift
					if category == "NP" {
						forward++
					} else {
						reverse++
					}
				}
				// With a fixed day offset, equal counts prove every run on each side
				// is covered. Partial candidates still participate in ambiguity checks.
				record := func(from, to string, count int) {
					if count == 0 {
						return
					}
					complete := !mixedOffsets && count == b.runs && count == a.runs
					assignJourneyRef(next, from, to, complete)
					assignJourneyRef(previous, to, from, complete)
				}
				record(base.PrimaryIdentifier, assoc.PrimaryIdentifier, forward)
				record(assoc.PrimaryIdentifier, base.PrimaryIdentifier, reverse)
			}
		}
	}
	linked, ambiguous := 0, 0
	for _, journey := range journeys {
		if journey == nil {
			continue
		}
		id := journey.PrimaryIdentifier
		n, p := next[id], previous[id]
		if n.ambiguous {
			ambiguous++
		}
		if p.ambiguous {
			ambiguous++
		}
		if n.complete && previous[n.ref].ref == id {
			journey.NextJourneyRef = n.ref
		}
		if p.complete && next[p.ref].ref == id {
			journey.PreviousJourneyRef = p.ref
		}
		if journey.NextJourneyRef != "" || journey.PreviousJourneyRef != "" {
			linked++
		}
	}
	return linked, ambiguous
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

func networkRailWeekdays(days string) (uint8, bool) {
	if len(days) != 7 {
		return 0, false
	}
	var mask uint8
	for index, value := range days {
		if value == '1' {
			mask |= 1 << index
		} else if value != '0' {
			return 0, false
		}
	}
	return mask, mask != 0
}

func associationDateOffset(indicator string) int {
	switch strings.TrimSpace(indicator) {
	case "N":
		return 1
	case "P":
		return -1
	default:
		return 0
	}
}

func journeyCIFValidity(journey *ctdf.Journey) journeyAssociationValidity {
	validity := journeyAssociationValidity{}
	if journey == nil || journey.Availability == nil {
		return validity
	}

	const dateLayout = "2006-01-02"
	hasRange := false
	for _, rule := range journey.Availability.Condition {
		if rule.Type != ctdf.AvailabilityDateRange {
			continue
		}
		parts := strings.Split(rule.Value, ":")
		if len(parts) != 2 {
			return validity
		}
		start, errStart := time.ParseInLocation(dateLayout, parts[0], time.UTC)
		end, errEnd := time.ParseInLocation(dateLayout, parts[1], time.UTC)
		if errStart != nil || errEnd != nil || end.Before(start) {
			return validity
		}
		if !hasRange || start.After(validity.start) {
			validity.start = start
		}
		if !hasRange || end.Before(validity.end) {
			validity.end = end
		}
		hasRange = true
	}
	if !hasRange {
		return validity
	}
	validity.valid = true

	var dayMask uint8
	for _, rule := range journey.Availability.Match {
		if rule.Type != ctdf.AvailabilityDayOfWeek {
			continue
		}
		index := -1
		for day, name := range daysOfWeek {
			if strings.EqualFold(rule.Value, name) {
				index = day
				break
			}
		}
		if index >= 0 {
			dayMask |= 1 << index
		}
	}
	if dayMask != 0 {
		validity.weekdays = dayMask
	}

	for _, rule := range journey.Availability.Exclude {
		if rule.Type != ctdf.AvailabilityDateRange {
			continue
		}
		parts := strings.Split(rule.Value, ":")
		if len(parts) != 2 {
			continue
		}
		start, errStart := time.ParseInLocation(dateLayout, parts[0], time.UTC)
		end, errEnd := time.ParseInLocation(dateLayout, parts[1], time.UTC)
		if errStart == nil && errEnd == nil && !end.Before(start) {
			validity.exclusions = append(validity.exclusions, journeyDateRange{start: start, end: end})
		}
	}
	return validity
}

func journeyRunsOnDate(validity journeyAssociationValidity, date time.Time) bool {
	if !validity.valid || date.Before(validity.start) || date.After(validity.end) {
		return false
	}
	weekdayIndex := (int(date.Weekday()) + 6) % 7
	if validity.weekdays&(1<<weekdayIndex) == 0 {
		return false
	}
	for _, exclusion := range validity.exclusions {
		if !date.Before(exclusion.start) && !date.After(exclusion.end) {
			return false
		}
	}
	return true
}

func assignJourneyRef(assignments map[string]journeyRefAssignment, journeyID, relatedID string, complete bool) {
	assignment, exists := assignments[journeyID]
	if !exists {
		assignments[journeyID] = journeyRefAssignment{ref: relatedID, complete: complete}
		return
	}
	if assignment.ref == relatedID {
		assignment.complete = assignment.complete || complete
	} else {
		assignment.ref = ""
		assignment.complete = false
		assignment.ambiguous = true
	}
	assignments[journeyID] = assignment
}

func logNetworkRailAssociationImport(recordCount, linkedJourneyCount, ambiguousRefCount int) {
	log.Info().
		Int("association_records", recordCount).
		Int("linked_journeys", linkedJourneyCount).
		Int("ambiguous_journey_refs", ambiguousRefCount).
		Msg("Applied Network Rail next/previous associations")
}
