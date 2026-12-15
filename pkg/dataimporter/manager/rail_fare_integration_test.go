package manager

import (
	"archive/zip"
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/formats/rsps5045"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestRailFareVersion(t *testing.T) {
	db := integrationMongoDB(t)
	ctx := t.Context()
	for _, name := range []string{"fare_leg_rules", "fare_offers", "fare_rail_conditions", "rsps5045_source_records"} {
		keys := bson.D{{Key: "datasetid", Value: 1}, {Key: "fareversionid", Value: 1}}
		if name == "rsps5045_source_records" {
			keys = append(keys, bson.E{Key: "filetype", Value: 1}, bson.E{Key: "sourcekey", Value: 1})
		} else {
			keys = append(keys, bson.E{Key: "primaryidentifier", Value: 1})
		}
		if _, err := db.Collection(name).Indexes().CreateOne(ctx, mongo.IndexModel{Keys: keys, Options: options.Index().SetUnique(true)}); err != nil {
			t.Fatal(err)
		}
	}
	const flows = 501
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	var manifest []string
	prefix, sequence := "RJFAF", "123"
	add := func(ext string, rows ...string) {
		name := prefix + sequence + "." + ext
		if ext != "DAT" {
			manifest = append(manifest, name)
		}
		member, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = fmt.Fprintf(member, "/!! Start of file\n/!! Content type: %s\n/!! Sequence: %s\n/!! Records: %d\n/!! Generated: 27/11/2026\n/!! Exporter: Travigo\n%s\n/!! End of file (27/11/2026)\n", ext, sequence, len(rows), strings.Join(rows, "\n")); err != nil {
			t.Fatal(err)
		}
	}
	add("TTY",
		fmt.Sprintf("%-28s%-15s2S%68s", "RSDS3112203001012020", "Anytime Single", ""),
		fmt.Sprintf("%-28s%-15s2S%68s", "RNPA3112203001012020", "Advance", ""),
	)
	add("RTE", fmt.Sprintf("%-263s", "RR000013112203001012020"))
	add("LOC", fmt.Sprintf("%-36s%-253s", "RL12345673112203001012020", "0123Example"))
	add("FSC", "R999901233112203001012020")
	restrictions := []string{fmt.Sprintf("%-136sNNY", "RRHCAAWeekdays")}
	for day := 1; day <= 28; day++ {
		restrictions = append(restrictions, fmt.Sprintf("RHDCAA01%02d01%02dYYYYYNN", day, day))
	}
	add("RST", restrictions...)
	var rows []string
	for i := range flows {
		rows = append(rows, fmt.Sprintf("RF0123456700001000 R3112203001012020%6s%07d", "", i), fmt.Sprintf("RT%07dSDS00000100AA", i))
	}
	// Duplicate across batches: the last price must win in both the
	// candidate and the saved snapshot used by the next change feed.
	rows = append(rows, "RT0000000SDS00000150AA", "RT0000000NPA00000010AA")
	add("FFL", rows...)
	add("DAT", manifest...)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var format rsps5045.Fares
	if err := format.ParseArchive(bytes.NewReader(archive.Bytes()), int64(archive.Len())); err != nil {
		t.Fatal(err)
	}
	src := &ctdf.DataSourceReference{DatasetID: "rail", FareVersionID: "candidate", ImportContext: ctx}
	start := time.Now()
	report, err := format.Import(datasets.DataSet{Identifier: "rail"}, src)
	if err != nil {
		t.Fatal(err)
	}
	if report.ImportedFareProducts != 1 || report.ImportedFareOffers != flows || report.ImportedFareRules != 2*flows {
		t.Fatalf("unexpected report %+v", report)
	}
	imported := time.Now()
	if err := validateFareVersion(ctx, "rail", "candidate"); err != nil {
		t.Fatal(err)
	}
	t.Logf("import %v validation %v total %v", imported.Sub(start), time.Since(imported), time.Since(start))
	for _, name := range []string{"fare_leg_rules", "fare_rail_conditions"} {
		var stats struct {
			Size  int64
			Count int64
		}
		if err := db.RunCommand(ctx, bson.D{{Key: "collStats", Value: name}}).Decode(&stats); err != nil {
			t.Fatal(err)
		}
		want := int64(2 * flows)
		if name == "fare_rail_conditions" {
			want = 2
		}
		if stats.Count != want {
			t.Fatalf("%s: %d records, want %d", name, stats.Count, want)
		}
		t.Logf("%s: %d records, %d bytes", name, stats.Count, stats.Size)
	}
	if _, err := db.Collection("fare_versions").InsertOne(ctx, ctdf.FareVersionHead{DatasetID: "rail", ActiveVersionID: "candidate", SourceSequence: "123"}); err != nil {
		t.Fatal(err)
	}
	archive.Reset()
	w = zip.NewWriter(&archive)
	manifest = nil
	prefix, sequence = "RJFAC", "124"
	add("FFL", "AT0000001SDS00000250AA", "IT0000001NPA00000010AA")
	add("DAT", manifest...)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var change rsps5045.Fares
	if err := change.ParseArchive(bytes.NewReader(archive.Bytes()), int64(archive.Len())); err != nil {
		t.Fatal(err)
	}
	next := &ctdf.DataSourceReference{DatasetID: "rail", FareVersionID: "next", ImportContext: ctx}
	if _, err := change.Import(datasets.DataSet{Identifier: "rail"}, next); err != nil {
		t.Fatal(err)
	}
	if err := validateFareVersion(ctx, "rail", "next"); err != nil {
		t.Fatal(err)
	}
	for version, prices := range map[string][]int64{"candidate": {150, 100}, "next": {150, 250}} {
		if n, err := db.Collection("rsps5045_source_records").CountDocuments(ctx, bson.M{"fareversionid": version, "sourcekey": bson.M{"$regex": "NPA"}}); err != nil || n != 0 {
			t.Fatalf("%s: excluded ticket stored in raw snapshot, rows=%d err=%v", version, n, err)
		}
		for i, price := range prices {
			var offer ctdf.FareOffer
			id := fmt.Sprintf("rail-rsps5045-offer-%07d-SDS-AA-20200101-20301231", i)
			if err := db.Collection("fare_offers").FindOne(ctx, bson.M{"fareversionid": version, "primaryidentifier": id}).Decode(&offer); err != nil || offer.Price.AmountMinor != price {
				t.Fatalf("%s %s: %v %v", version, id, offer.Price, err)
			}
		}
	}
	if err := deleteFareVersionRecords(ctx, "rail", []string{"next"}); err != nil {
		t.Fatal(err)
	}
	// A definition from a different version must never satisfy this reference.
	if _, err := db.Collection("fare_rail_conditions").UpdateMany(ctx, bson.M{}, bson.M{"$set": bson.M{"fareversionid": "previous"}}); err != nil {
		t.Fatal(err)
	}
	if err := validateFareVersion(ctx, "rail", "candidate"); err == nil || !strings.Contains(err.Error(), "railconditions.sharedrefs") {
		t.Fatalf("expected missing conditions, got %v", err)
	}
	if err := deleteFareVersionRecords(ctx, "rail", []string{"previous"}); err != nil {
		t.Fatal(err)
	}
	if n, err := db.Collection("fare_rail_conditions").CountDocuments(ctx, bson.M{}); err != nil || n != 0 {
		t.Fatalf("retired definitions: %d %v", n, err)
	}
}

func TestFareRetirementProtectsLiveVersions(t *testing.T) {
	db := integrationMongoDB(t)
	ctx := t.Context()
	head := ctdf.FareVersionHead{DatasetID: "rail", SourceSequence: "123", ActiveVersionID: "active", PreviousVersionID: "previous", StagingFareVersionID: "candidate", PendingRetiredVersionIDs: []string{"old", "older"}, StagingCleanupVersionIDs: []string{"abandoned"}, LeaseOwner: "test", ActivationFence: 1, LeaseExpiresAt: time.Now().Add(time.Minute)}
	if _, err := db.Collection("fare_versions").InsertOne(ctx, head); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"active", "previous", "candidate", "old", "older", "abandoned"} {
		if _, err := db.Collection("fare_rail_conditions").InsertOne(ctx, bson.M{"datasetid": "rail", "fareversionid": version}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Collection("rsps5045_fare_staging").InsertOne(ctx, bson.M{"runid": version}); err != nil {
			t.Fatal(err)
		}
	}
	lease := fareActivationLease{ctx: ctx, datasetID: "rail", owner: "test", fence: 1}
	for range 2 {
		if err := lease.cleanupPendingFareVersions(); err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []string{"active", "previous", "candidate"} {
		if err := db.Collection("fare_rail_conditions").FindOne(ctx, bson.M{"fareversionid": version}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := db.Collection("fare_rail_conditions").CountDocuments(ctx, bson.M{}); err != nil || n != 3 {
		t.Fatalf("definitions %d: %v", n, err)
	}
	if n, err := db.Collection("rsps5045_fare_staging").CountDocuments(ctx, bson.M{"runid": bson.M{"$ne": "candidate"}}); err != nil || n != 0 {
		t.Fatalf("staging %d: %v", n, err)
	}
	if err := db.Collection("rsps5045_fare_staging").FindOne(ctx, bson.M{"runid": "candidate"}).Err(); err != nil {
		t.Fatal(err)
	}
	var current ctdf.FareVersionHead
	if err := db.Collection("fare_versions").FindOne(ctx, bson.M{}).Decode(&current); err != nil {
		t.Fatal(err)
	}
	if len(current.PendingRetiredVersionIDs) != 0 || len(current.StagingCleanupVersionIDs) != 1 {
		t.Fatalf("unexpected head %+v", current)
	}
}
