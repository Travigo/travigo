package cif

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
)

func workingJourney(uid, id string) *ctdf.Journey {
	return &ctdf.Journey{PrimaryIdentifier: id, OtherIdentifiers: map[string]string{"TrainUID": uid}}
}

func TestImportPartialWorkingCalendars(t *testing.T) {
	// Synthetic snapshot using the Network Rail JSON field names, including
	// nullable suffixes. A single schedule can have several dated workings.
	var record networkRailScheduleRecord
	if err := json.Unmarshal([]byte(`{"JsonAssociationV1":{
		"transaction_type":"Create","main_train_uid":"A12345","assoc_train_uid":"B12345",
		"assoc_start_date":"2026-12-14","assoc_end_date":"2027-05-15","assoc_days":"1111100",
		"category":"NP","date_indicator":"S","location":"CAMBDGE","base_location_suffix":null,
		"assoc_location_suffix":null,"diagram_type":"T","CIF_stp_indicator":"P"}}`), &record); err != nil {
		t.Fatal(err)
	}
	weekday := *record.Association
	weekend := weekday
	weekend.AssocTrainUID, weekend.Days = "C12345", "0000011"
	cancel := weekday
	cancel.STPIndicator, cancel.Category, cancel.DateIndicator, cancel.DiagramType = "C", "", "", ""
	cancel.StartDate, cancel.EndDate = "2026-12-16", "2026-12-16"
	different := cancel
	different.BaseLocationSuffix, different.EndDate = "2", "2026-12-18"

	base := workingJourney("A12345", "base")
	base.NextJourneyRef = "legacy"
	b := workingJourney("B12345", "b")
	overlay := workingJourney("B12345", "b-overlay")
	c := workingJourney("C12345", "c")
	linked, invalid := applyNetworkRailAssociations([]*ctdf.Journey{base, overlay, b, c}, []networkRailAssociationRecord{cancel, weekday, weekend, different})
	if linked != 4 || invalid != 0 || base.NextJourneyRef != "" || len(b.WorkingAssociations) != 1 || b.WorkingAssociations[0].Next {
		t.Fatalf("unexpected links: %d, %d, %+v", linked, invalid, base.WorkingAssociations)
	}

	raw, err := bson.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var published ctdf.Journey
	if err := bson.Unmarshal(raw, &published); err != nil {
		t.Fatal(err)
	}
	links := published.WorkingAssociations
	if len(links) != 2 || len(links[0].Rules) != 2 || !links[0].Next || !slices.Equal(links[0].JourneyRefs, []string{"b", "b-overlay"}) {
		t.Fatalf("expected one group per working, not per service day: %+v", links)
	}
	for day, want := range map[string][]string{
		"2026-12-14": {"b", "b-overlay"}, "2026-12-16": nil, "2026-12-17": {"b", "b-overlay"},
		"2026-12-19": {"c"}, "2027-05-15": {"c"}, "2027-05-16": nil,
	} {
		date, _ := time.Parse(ctdf.YearMonthDayFormat, day)
		var got []string
		for _, link := range links {
			if len(link.RelatedServiceDates(date)) > 0 {
				got = append(got, link.JourneyRefs...)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v want %v", day, got, want)
		}
	}
}

func TestWorkingPrecedenceAndReverseDate(t *testing.T) {
	day, _ := time.Parse(ctdf.YearMonthDayFormat, "2026-12-16")
	perm := networkRailAssociationRecord{TransactionType: "N", MainTrainUID: "A", AssocTrainUID: "B", StartDate: "261216", EndDate: "261216", Days: "0010000", Category: "NP", DateIndicator: "S", STPIndicator: "P"}
	change := func(stp, category, indicator string) networkRailAssociationRecord {
		r := perm
		r.STPIndicator, r.Category, r.DateIndicator = stp, category, indicator
		return r
	}
	overnight := change("O", "NP", "N")
	bad := change("C", "", "")
	bad.Days = "bad"
	for _, tc := range []struct {
		name  string
		rules []networkRailAssociationRecord
		want  string
	}{
		{"next", []networkRailAssociationRecord{overnight, perm}, "2026-12-17"},
		{"previous", []networkRailAssociationRecord{perm, change("N", "NP", "P")}, "2026-12-15"},
		{"duplicate", []networkRailAssociationRecord{perm, perm}, "2026-12-16"},
		{"blank", []networkRailAssociationRecord{perm, change("O", "", "")}, ""},
		{"join", []networkRailAssociationRecord{perm, change("O", "JJ", "S")}, ""},
		{"divide", []networkRailAssociationRecord{change("P", "VV", "S")}, ""},
		{"cancel beats overlay", []networkRailAssociationRecord{perm, change("C", "", ""), overnight}, ""},
		{"conflict", []networkRailAssociationRecord{overnight, change("O", "NP", "P"), overnight}, ""},
		{"invalid exception", []networkRailAssociationRecord{perm, bad}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := workingJourney("A", "a"), workingJourney("B", "b")
			applyNetworkRailAssociations([]*ctdf.Journey{a, b}, tc.rules)
			var dates []time.Time
			for _, link := range a.WorkingAssociations {
				dates = append(dates, link.RelatedServiceDates(day)...)
			}
			if tc.want == "" {
				if len(dates) > 0 {
					t.Fatalf("unexpected working: %v", dates)
				}
				for _, link := range b.WorkingAssociations {
					if len(link.RelatedServiceDates(day.AddDate(0, 0, 1))) != 0 {
						t.Fatal("suppressed overnight link returned in reverse")
					}
				}
				return
			}
			if len(dates) != 1 || dates[0].Format(ctdf.YearMonthDayFormat) != tc.want {
				t.Fatalf("got %v want %s", dates, tc.want)
			}
			if reverse := b.WorkingAssociations[0].RelatedServiceDates(dates[0]); len(reverse) != 1 || !reverse[0].Equal(day) {
				t.Fatalf("wrong inverse: %v", reverse)
			}
		})
	}
}
