package naptan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type mockWriter func(context.Context, []mongo.WriteModel) (*mongo.BulkWriteResult, error)

func (f mockWriter) BulkWrite(ctx context.Context, models []mongo.WriteModel, _ ...*options.BulkWriteOptions) (*mongo.BulkWriteResult, error) {
	return f(ctx, models)
}

func TestImportCountsAcknowledgedStationsAndGroups(t *testing.T) {
	points := []*StopPoint{}
	for i, kind := range []string{"BCT", "RLY", "MET", "FER", "RPL"} {
		p := testStopPoint(kind)
		p.AtcoCode = fmt.Sprintf("test-%d", i)
		points = append(points, p)
	}
	doc := NaPTAN{StopPoints: points, StopAreas: []*StopArea{{StopAreaCode: "area"}}}
	ack := mockWriter(func(_ context.Context, models []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
		return &mongo.BulkWriteResult{MatchedCount: int64(len(models))}, nil
	})
	report, err := doc.importWithWriters(context.Background(), datasets.DataSet{Identifier: "gb-dft-naptan"}, &ctdf.DataSourceReference{}, ack, ack)
	if err != nil || report.ImportedStops != 4 || report.ImportedStopGroups != 1 {
		t.Fatalf("report %#v, err %v", report, err)
	}
}

func TestNationalSnapshotMissingStationClassDoesNotWrite(t *testing.T) {
	doc := NaPTAN{StopPoints: []*StopPoint{testStopPoint("BCT"), testStopPoint("RLY"), testStopPoint("MET")}, StopAreas: []*StopArea{{StopAreaCode: "area"}}}
	never := mockWriter(func(_ context.Context, _ []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
		t.Error("attempted to write an incomplete national snapshot")
		return nil, nil
	})
	if _, err := doc.importWithWriters(context.Background(), datasets.DataSet{Identifier: "gb-dft-naptan"}, nil, never, never); err == nil || !strings.Contains(err.Error(), "FER") {
		t.Fatalf("expected missing ferry station error, got %v", err)
	}
}

func TestWriteBatchesBoundsConcurrencyAndCountsMatches(t *testing.T) {
	var active, peak atomic.Int32
	writer := mockWriter(func(_ context.Context, models []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
		n := active.Add(1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		time.Sleep(time.Millisecond)
		active.Add(-1)
		return &mongo.BulkWriteResult{MatchedCount: int64(len(models))}, nil
	})
	build := func(batch []int) []mongo.WriteModel {
		return make([]mongo.WriteModel, len(batch))
	}
	count, err := writeBatches(context.Background(), writer, "test", make([]int, 40), 3, build)
	if err != nil || count != 40 || peak.Load() > defaultImportWorkers {
		t.Fatalf("count %d, peak %d, error %v", count, peak.Load(), err)
	}
	failed := errors.New("socket EOF")
	broken := mockWriter(func(_ context.Context, _ []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
		return &mongo.BulkWriteResult{MatchedCount: 1}, failed
	})
	if count, err := writeBatches(context.Background(), broken, "test", []int{1, 2}, 2, build); count != 0 || !errors.Is(err, failed) {
		t.Fatalf("count %d, err %v", count, err)
	}
	incomplete := mockWriter(func(_ context.Context, _ []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
		return &mongo.BulkWriteResult{MatchedCount: 1}, nil
	})
	if count, err := writeBatches(context.Background(), incomplete, "test", []int{1, 2}, 2, build); count != 0 || err == nil {
		t.Fatalf("count %d, err %v", count, err)
	}
}

func TestParseRequiresCompleteNaPTANRoot(t *testing.T) {
	const root = `<NaPTAN CreationDateTime="2026-12-22T00:00:00" ModificationDateTime="2026-12-22T00:00:00" SchemaVersion="2.5">`
	const point = `<StopPoint><AtcoCode>test</AtcoCode><Descriptor><CommonName>Test</CommonName></Descriptor><Place><Location><Translation><Longitude>-0.1</Longitude><Latitude>51.5</Latitude></Translation></Location></Place><StopClassification><StopType>RLY</StopType></StopClassification></StopPoint>`
	for _, tc := range []struct {
		name, xml string
		success   bool
	}{
		{"full", root + "<StopPoints>" + point + "</StopPoints></NaPTAN>", true},
		{"UTF-8 BOM", "\uFEFF<?xml version=\"1.0\" encoding=\"utf-8\"?>" + root + point + "</NaPTAN>", true},
		{"truncated after complete stop", root + "<StopPoints>" + point, false},
		{"truncated stop", root + "<StopPoints><StopPoint>", false},
		{"wrong root", "<response>" + point + "</response>", false},
		{"empty document", root + "</NaPTAN>", false},
		{"second root", root + point + "</NaPTAN><Other/>", false},
		{"trailing garbage", root + point + "</NaPTAN>garbage", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc NaPTAN
			if err := doc.ParseFile(strings.NewReader(tc.xml)); (err == nil) != tc.success {
				t.Fatalf("parse returned %v", err)
			}
		})
	}
}

func TestLastStationBatchFailureAbortsCompletedEarlierBatch(t *testing.T) {
	doc := NaPTAN{StopAreas: []*StopArea{{StopAreaCode: "area"}}}
	for i := range defaultStationStopBatchSize + 1 {
		kind := "RLY"
		if i == 0 {
			kind = "MET"
		} else if i == 1 {
			kind = "FER"
		}
		p := testStopPoint(kind)
		p.AtcoCode = fmt.Sprintf("station-%d", i)
		doc.StopPoints = append(doc.StopPoints, p)
	}
	earlierBatch := make(chan struct{})
	failure := errors.New("ReplicaSetNoPrimary")
	stops := mockWriter(func(_ context.Context, models []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
		if len(models) == defaultStationStopBatchSize {
			close(earlierBatch)
			return &mongo.BulkWriteResult{MatchedCount: int64(len(models))}, nil
		}
		<-earlierBatch
		return nil, failure
	})
	groups := mockWriter(func(_ context.Context, models []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
		return &mongo.BulkWriteResult{UpsertedCount: int64(len(models))}, nil
	})
	report, err := doc.importWithWriters(context.Background(), datasets.DataSet{Identifier: "gb-dft-naptan"}, nil, stops, groups)
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "station stops batch 1") || report.ImportedStops != 0 {
		t.Fatalf("failed final station batch returned report %+v, error %v", report, err)
	}
}

func TestImplicitNationalGridCoordinates(t *testing.T) {
	const xml = `<NaPTAN CreationDateTime="2026-12-24T13:21:00" ModificationDateTime="2026-12-24T13:21:00" SchemaVersion="2.4"><StopPoints>
 <StopPoint><AtcoCode>6170882</AtcoCode><Descriptor><CommonName>Raillies Road</CommonName></Descriptor><Place><Location><Easting>220775</Easting><Northing>660816</Northing></Location></Place></StopPoint>
 </StopPoints></NaPTAN>`
	var doc NaPTAN
	if err := doc.ParseFile(strings.NewReader(xml)); err != nil {
		t.Fatal(err)
	}
	l := doc.StopPoints[0].Location
	if l.Latitude < 55.807 || l.Latitude > 55.808 || l.Longitude < -4.862 || l.Longitude > -4.861 {
		t.Fatalf("expected Largs, got %+v", l)
	}
	for _, tc := range []struct {
		longitude string
		wantGrid  bool
	}{
		{"", true}, {"<Longitude>0</Longitude>", false},
	} {
		partial := strings.Replace(xml, "</Northing>", "</Northing><Translation><Latitude>51.5</Latitude>"+tc.longitude+"</Translation>", 1)
		if err := doc.ParseFile(strings.NewReader(partial)); err != nil {
			t.Fatal(err)
		}
		got := doc.StopPoints[0].Location
		if tc.wantGrid {
			if got.Latitude != l.Latitude || got.Longitude != l.Longitude {
				t.Fatalf("missing longitude did not use grid: %+v", got)
			}
		} else if got.Latitude != 51.5 || got.Longitude != 0 {
			t.Fatalf("lost explicit meridian coordinate: %+v", got)
		}
	}
	for _, loc := range []Location{
		{Latitude: 51.5, Longitude: 0, Easting: "220775", Northing: "660816", GridType: "UKOS"},
		{Easting: "220775", Northing: "660816", GridType: "unknown"},
		{Easting: "0", Northing: "0"},
		{Easting: "invalid", Northing: "660816"},
	} {
		before := loc
		loc.UpdateCoordinates()
		if loc != before {
			t.Errorf("unexpected conversion of %+v to %+v", before, loc)
		}
	}
}

func TestWithdrawnBusDirection(t *testing.T) {
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set TRAVIGO_TEST_MONGODB_URI for NaPTAN refresh test")
	}
	ctx := t.Context()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	require.NoError(t, err)
	defer client.Disconnect(ctx)
	db := client.Database("naptan_refresh_" + primitive.NewObjectID().Hex())
	defer db.Drop(ctx)
	coll := db.Collection("stops_raw")
	p := testStopPoint("BCT")
	station := testStopPoint("RLY").ToCTDF()
	station.Platforms = []*ctdf.StopPlatform{{PrimaryIdentifier: "old-platform"}}
	station.OtherIdentifiers = append(station.OtherIdentifiers, "old-platform")
	_, err = coll.InsertOne(ctx, station)
	require.NoError(t, err)
	p.StopClassification.OnStreet.Bus = &BusStopClassification{Bearing: "N"}
	p.Descriptor.Indicator = "N-bound"
	write := func() {
		_, err := coll.UpdateOne(ctx, bson.M{"primaryidentifier": p.ToCTDF().PrimaryIdentifier}, naptanStopUpdate(p.ToCTDF()), options.Update().SetUpsert(true))
		require.NoError(t, err)
	}
	write()
	require.NoError(t, coll.FindOne(ctx, bson.M{"active": true, "bearing": "N", "descriptor": "N-bound"}).Err())
	var ordinary ctdf.Stop
	require.NoError(t, coll.FindOne(ctx, bson.M{"primaryidentifier": station.PrimaryIdentifier}).Decode(&ordinary))
	require.Empty(t, ordinary.Platforms)
	require.NotContains(t, ordinary.GetAllStopIDs(), "old-platform")
	p.Status = "inactive"
	p.Descriptor.Indicator = ""
	p.StopClassification.OnStreet.Bus.Bearing = ""
	write()
	require.NoError(t, coll.FindOne(ctx, bson.M{"active": false, "bearing": bson.M{"$exists": false}, "descriptor": bson.M{"$exists": false}}).Err())
}
