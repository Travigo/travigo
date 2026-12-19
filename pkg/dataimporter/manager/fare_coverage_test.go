package manager

import (
	"slices"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
)

func TestFareCoveragePreservesActiveFeeds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prior   []string
		blocked bool
	}{
		{"failed existing feed", []string{"kept", "failed", "withdrawn"}, true},
		{"failed new feed", []string{"kept", "withdrawn"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := datasets.DataImportReport{FareFeedsExpected: []string{"kept", "failed"}, FareFeedsSucceeded: []string{"kept"}, FareFeedsFailed: []string{"failed"}}
			compareFareFeedCoverage(tc.prior, &report)
			if report.FarePublicationBlocked != tc.blocked || !slices.Equal(report.FareFeedsWithdrawn, []string{"withdrawn"}) {
				t.Fatalf("unexpected coverage %+v", report)
			}
		})
	}
}

func TestFareCoverageChecksActiveVersionWithAndWithoutManifest(t *testing.T) {
	db := integrationMongoDB(t)
	ctx := t.Context()
	if _, err := db.Collection("fare_versions").InsertOne(ctx, ctdf.FareVersionHead{DatasetID: "bods", ActiveVersionID: "active"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("fare_products").InsertOne(ctx, ctdf.FareProduct{FareRecord: ctdf.FareRecord{DatasetID: "bods", FareVersionID: "active", SourceIdentifier: "bods-feed-7:ticket"}}); err != nil {
		t.Fatal(err)
	}
	for _, withManifest := range []bool{false, true} {
		if withManifest {
			if _, err := db.Collection("dataset_import_reports").InsertOne(ctx, datasets.DataImportReport{DatasetIdentifier: "bods", FareCandidateVersion: "active", FareFeedsSucceeded: []string{"7", "8"}}); err != nil {
				t.Fatal(err)
			}
		}
		report := datasets.DataImportReport{FareFeedsExpected: []string{"7", "9"}, FareFeedsSucceeded: []string{"9"}, FareFeedsFailed: []string{"7"}}
		if err := checkFareFeedCoverage(ctx, "bods", &report); err != nil {
			t.Fatal(err)
		}
		if !report.FarePublicationBlocked || slices.Contains(report.FareFeedsWithdrawn, "8") != withManifest {
			t.Fatalf("manifest %t: %+v", withManifest, report)
		}
	}
}
