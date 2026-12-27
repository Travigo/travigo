package datalinker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

func fixtureStop(id, dataset string, metres float64) matchStop {
	return matchStop{Stop: ctdf.Stop{PrimaryIdentifier: id, PrimaryName: "High Street", DataSource: &ctdf.DataSourceReference{DatasetID: dataset}, Active: true, TransportTypes: []ctdf.TransportType{ctdf.TransportTypeBus}, Location: &ctdf.Location{Type: "Point", Coordinates: []float64{1, 51 + metres/metresPerDegree}}}}
}

func TestBusRoadSides(t *testing.T) {
	for _, tc := range []struct {
		label, bearingA, bearingB, descA, descB string
		distance                                float64
		want                                    string
	}{
		{"same pin and route without direction", "", "", "", "", 0, "medium"},
		{"only one direction", "N", "", "", "", 2, "medium"},
		{"opposite sides", "N", "S", "", "", 5, "conflicting"},
		{"direction indicators", "", "", "N-bound", "Southbound", 2, "conflicting"},
		{"ambiguous", "N", "N", "Southbound", "", 1, "conflicting"},
		{"adjacent and opposite", "N", "N", "adj", "opp", 3, "medium"},
		{"farther apart", "N", "N", "", "", 9, "medium"},
		{"same direction", "NE", "", "", "north-east bound", 5, "high"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			a, b := fixtureStop("a", "1", 0), fixtureStop("b", "2", tc.distance)
			a.Bearing, b.Bearing = tc.bearingA, tc.bearingB
			a.Descriptor, b.Descriptor = tc.descA, tc.descB
			a.LinkServices, b.LinkServices = []string{"12"}, []string{"12"}
			for _, pair := range [][2]*matchStop{{&a, &b}, {&b, &a}} {
				level, why := classifyStops(pair[0], pair[1], tc.distance)
				require.Equal(t, tc.want, level, why)
			}
		})
	}
}

func TestRailBoardingIndicators(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"Inbound", "Outbound", "medium"},
		{"N-bound", "", "medium"},
		{"N-bound", "Southbound", "conflicting"},
		{"N-bound", "Northbound", "high"},
	} {
		a, b := fixtureStop("a", "1", 0), fixtureStop("b", "2", 3)
		for _, s := range []*matchStop{&a, &b} {
			s.TransportTypes = []ctdf.TransportType{ctdf.TransportTypeRail}
			s.LinkServices = []string{"R"}
		}
		a.Descriptor, b.Descriptor = tc.a, tc.b
		level, reason := classifyStops(&a, &b, 3)
		require.Equal(t, tc.want, level, reason)
	}
}

func TestStationMatches(t *testing.T) {
	a, b := fixtureStop("a", "1", 0), fixtureStop("b", "2", 12)
	a.PrimaryName, b.PrimaryName = "Bruxelles-Midi", "BRUXELLES MIDI Station"
	for _, s := range []*matchStop{&a, &b} {
		s.LocationType = "1"
		s.TransportTypes = []ctdf.TransportType{ctdf.TransportTypeRail}
	}
	check := func(want string) {
		t.Helper()
		level, reason := classifyStops(&a, &b, 12)
		require.Equal(t, want, level, reason)
	}
	check("high")
	b.LocationType = "0"
	check("conflicting")
	b.LocationType = "1"
	b.PlatformCode = "A"
	check("medium")
	a.PlatformCode = "B"
	check("conflicting")
	a.PlatformCode = "A"
	a.OtherIdentifiers, b.OtherIdentifiers = []string{"gb-crs-ABC"}, []string{"gb-crs-DEF"}
	check("conflicting")
	a.OtherIdentifiers = nil
	b.TransportTypes = nil
	check("medium")
	b.TransportTypes = []ctdf.TransportType{ctdf.TransportTypeBus}
	check("conflicting")
}

func TestNoChaining(t *testing.T) {
	for _, tc := range []struct {
		label, third string
		offset       float64
		want         int
	}{
		{"chain", "3", 12, 0}, {"same feed ambiguity", "1", 7, 0}, {"complete", "3", 7, 1},
	} {
		t.Run(tc.label, func(t *testing.T) {
			p := stopPlan{exact: newIdentifierGroups(), proposed: newIdentifierGroups()}
			stops := []matchStop{fixtureStop("a", "1", 0), fixtureStop("b", "2", 6), fixtureStop("c", tc.third, tc.offset)}
			for i := range stops {
				stops[i].Bearing = "S"
				for j := 0; j < i; j++ {
					require.NoError(t, p.consider(&stops[i], &stops[j]))
				}
			}
			p.finish()
			require.Len(t, p.exact.finish(), tc.want)
		})
	}
}

func TestLinkedStopMetadata(t *testing.T) {
	a, b := fixtureStop("a", "1", 0), fixtureStop("b", "2", 2)
	a.Location = nil
	a.PrimaryName = "High St"
	a.PlatformCode = "P2"
	a.TransportTypes = []ctdf.TransportType{ctdf.TransportTypeCoach}
	a.Associations = []*ctdf.Association{{Type: "stop_group", AssociatedIdentifier: "g"}}
	a.Platforms = []*ctdf.StopPlatform{{PrimaryIdentifier: "p"}}
	a.Accessibility = &ctdf.AccessibilityProfile{WheelchairAccess: "yes"}
	out := mergeStops([]*ctdf.Stop{&a.Stop, &b.Stop})
	require.Equal(t, "High Street", out.PrimaryName)
	require.Equal(t, "P2", out.PlatformCode)
	c := a.Stop
	c.PrimaryIdentifier = "c"
	c.PlatformCode = "P3"
	require.Empty(t, mergeStops([]*ctdf.Stop{&a.Stop, &b.Stop, &c}).PlatformCode)
	require.Equal(t, []string{"High St"}, out.AlternativeNames)
	require.ElementsMatch(t, []ctdf.TransportType{ctdf.TransportTypeBus, ctdf.TransportTypeCoach}, out.TransportTypes)
	require.Equal(t, a.Associations, out.Associations)
	require.Equal(t, a.Accessibility, out.Accessibility)
	require.Equal(t, a.Platforms, out.Platforms)
}

func testDuplicateDiscovery(t *testing.T, db *mongo.Database) {
	ctx := t.Context()
	raw, stage := db.Collection("discovery_raw"), db.Collection("discovery_stage")
	var input []any
	for i, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		s := fixtureStop(id, id, float64(i/2)*500+float64(i%2)*3)
		switch id {
		case "a", "b":
			s.Bearing = "N"
		case "c":
			s.PrimaryName += " (N-bound)"
		case "d":
			s.PrimaryName += " (S-bound)"
		case "e", "f":
			s.OtherIdentifiers = []string{"gb-atco-1", "shared-untrusted"}
		case "g", "h":
			s.OtherIdentifiers = []string{"gb-atco-2", "shared-untrusted"}
		case "i", "j":
			s.OtherIdentifiers = []string{"gb-atco-3"}
			if id == "j" {
				s.Location.Coordinates[1] += 1
			}
		case "k", "l":
			s.LocationType = "1"
			s.TransportTypes = []ctdf.TransportType{ctdf.TransportTypeRail}
			s.Location.Coordinates = []float64{179.99999, 51}
			if id == "l" {
				s.Location.Coordinates[0] *= -1
			}
		}
		input = append(input, s)
	}
	for _, c := range []*mongo.Collection{raw, stage} {
		_, err := c.InsertMany(ctx, input)
		require.NoError(t, err)
	}
	_, err := db.Collection("stops").InsertOne(ctx, ctdf.BaseRecord{PrimaryIdentifier: "tmr-stop-old", OtherIdentifiers: []string{"a", "b", "tmr-stop-old"}})
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, reportStopDuplicates(ctx, raw, &buf))
	dec := json.NewDecoder(&buf)
	levels := map[string]string{}
	for dec.More() {
		var row duplicateRow
		require.NoError(t, dec.Decode(&row))
		levels[row.A+row.B] = row.Confidence
	}
	require.Equal(t, map[string]string{"ab": "high", "cd": "conflicting", "ef": "confirmed", "gh": "confirmed", "ij": "conflicting", "kl": "high"}, levels)
	linker := NewLinker[*ctdf.Stop]("stop", stopLinkPipeline())
	require.NoError(t, linker.mergeStaged(ctx, raw, stage))
	for c, n := range map[*mongo.Collection]int64{raw: 12, stage: 8} {
		got, err := c.CountDocuments(ctx, bson.M{})
		require.NoError(t, err)
		require.Equal(t, n, got)
	}
	var linked ctdf.Stop
	require.NoError(t, stage.FindOne(ctx, bson.M{"otheridentifiers": "a"}).Decode(&linked))
	require.Contains(t, linked.OtherIdentifiers, "b")
	require.Contains(t, linked.OtherIdentifiers, "tmr-stop-old")
	id := linked.PrimaryIdentifier
	require.NoError(t, copyLinkedStopsWithPublicationToken(ctx, stage, "stops", "test"))
	_, err = raw.UpdateMany(ctx, bson.M{"primaryidentifier": bson.M{"$in": bson.A{"a", "b"}}}, bson.M{"$inc": bson.M{"location.coordinates.0": 0.00001}})
	require.NoError(t, err)
	next := db.Collection("next")
	cur, err := raw.Aggregate(ctx, mongo.Pipeline{{{Key: "$out", Value: next.Name()}}})
	require.NoError(t, err)
	cur.Close(ctx)
	require.NoError(t, linker.mergeStaged(ctx, raw, next))
	require.NoError(t, next.FindOne(ctx, bson.M{"primaryidentifier": id, "otheridentifiers": "tmr-stop-old"}).Err())
	require.NoError(t, stage.FindOne(ctx, bson.M{"otheridentifiers": "e"}).Decode(&linked))
	require.NotContains(t, linked.OtherIdentifiers, "g")
}

func testManualStopMerge(t *testing.T, db *mongo.Database) {
	ctx := t.Context()
	raw := db.Collection("manual_raw")
	a, b := fixtureStop("feed-a-stop", "feed-a", 0), fixtureStop("feed-b-stop", "feed-b", 25)
	marker := ctdf.Stop{PrimaryIdentifier: "travigo-internalmerge-example", OtherIdentifiers: []string{a.PrimaryIdentifier, b.PrimaryIdentifier}, DataSource: &ctdf.DataSourceReference{DatasetID: "travigo-insert-record"}}
	_, err := raw.InsertMany(ctx, []any{a, b, marker})
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, reportStopDuplicates(ctx, raw, &buf))
	var row duplicateRow
	require.NoError(t, json.Unmarshal(buf.Bytes(), &row))
	require.Equal(t, "confirmed", row.Confidence)
	require.Equal(t, "explicit merge", row.Reason)
}

func stageFixture(t *testing.T, db *mongo.Database, rows ...any) *mongo.Collection {
	t.Helper()
	ctx := t.Context()
	raw, stage := db.Collection("fixture_raw"), db.Collection("fixture_stage")
	for _, coll := range []*mongo.Collection{raw, stage} {
		require.NoError(t, coll.Drop(ctx))
		_, err := coll.InsertMany(ctx, rows)
		require.NoError(t, err)
	}
	require.NoError(t, NewLinker[*ctdf.Stop]("stop", stopLinkPipeline()).mergeStaged(ctx, raw, stage))
	return stage
}

func testBoardingOwnership(t *testing.T, db *mongo.Database) {
	a, b, c := fixtureStop("north", "A", 0), fixtureStop("gb-atco-X", "B", 2), fixtureStop("south", "C", 4)
	a.Bearing, b.Bearing, c.Bearing = "N", "N", "S"
	b.OtherIdentifiers = []string{"gb-atco-X", "shared"}
	c.OtherIdentifiers = []string{"gb-atco-X", "shared"}
	c.Platforms = []*ctdf.StopPlatform{{PrimaryIdentifier: "gb-atco-X"}}
	marker := ctdf.Stop{PrimaryIdentifier: "travigo-internalmerge-road", OtherIdentifiers: []string{a.PrimaryIdentifier, b.PrimaryIdentifier}, DataSource: &ctdf.DataSourceReference{DatasetID: "travigo-insert-record"}}
	for _, rows := range [][]any{{b, c}, {a, b, c, marker}} {
		stage := stageFixture(t, db, rows...)
		var north, south ctdf.Stop
		require.NoError(t, stage.FindOne(t.Context(), bson.M{"otheridentifiers": "gb-atco-X"}).Decode(&north))
		require.NoError(t, stage.FindOne(t.Context(), bson.M{"primaryidentifier": "south"}).Decode(&south))
		if len(rows) > 2 {
			require.Contains(t, north.GetAllStopIDs(), "north")
		}
		require.NotContains(t, north.GetAllStopIDs(), "shared")
		require.Equal(t, []string{"south"}, south.GetAllStopIDs())
		require.False(t, overlaps(north.GetAllStopIDs(), south.GetAllStopIDs()))
	}
}

func testStopPublication(t *testing.T, db *mongo.Database) {
	ctx := t.Context()
	previous := database.Instance
	database.Instance = &database.MongoInstance{Database: db, Client: db.Client()}
	defer func() { database.Instance = previous }()
	versions, live := db.Collection("dataset_versions"), db.Collection("stops")
	require.NoError(t, live.Drop(ctx))
	for _, dataset := range []string{"A", "B", "unrelated"} {
		_, err := versions.InsertOne(ctx, bson.M{"dataset": dataset})
		require.NoError(t, err)
	}
	a, b := fixtureStop("source-a", "A", 0), fixtureStop("source-b", "B", 2)
	a.Bearing, b.Bearing = "N", "N"
	a.CreationDateTime, b.CreationDateTime = time.Unix(1, 0), time.Unix(2, 0)
	a.OtherIdentifiers = []string{"gb-nlc-old"}
	_, err := live.InsertOne(ctx, ctdf.BaseRecord{PrimaryIdentifier: "tmr-stop-legacy", OtherIdentifiers: []string{"source-a", "source-b", "gb-nlc-old"}})
	require.NoError(t, err)
	publish := func(want []string, rows ...any) {
		t.Helper()
		stage := stageFixture(t, db, rows...)
		_, err := versions.UpdateMany(ctx, bson.M{}, bson.M{"$set": bson.M{"indexedstopsversion": time.Now()}})
		require.NoError(t, err)
		token, _, err := beginLinkedStopChangePublication(ctx)
		require.NoError(t, err)
		require.NoError(t, publishLinkedStops(ctx, stage, live, token))
		got, err := versions.Distinct(ctx, "dataset", bson.M{"indexedstopsversion": bson.M{"$exists": false}})
		require.NoError(t, err)
		require.ElementsMatch(t, want, got)
	}
	lookup := func(id string) ctdf.Stop {
		t.Helper()
		var s ctdf.Stop
		require.NoError(t, live.FindOne(ctx, bson.M{"otheridentifiers": id}).Decode(&s))
		return s
	}
	publish([]string{"A", "B", "unrelated"}, a, b)
	merged := lookup("tmr-stop-legacy")
	require.Equal(t, "A", merged.DataSource.DatasetID)
	a.CreationDateTime = time.Unix(3, 0)
	publish([]string{"A", "B"}, a, b)
	require.Equal(t, "B", lookup(merged.PrimaryIdentifier).DataSource.DatasetID)
	a.OtherIdentifiers = nil
	publish([]string{"B"}, a, b)
	require.Equal(t, merged.PrimaryIdentifier, lookup("tmr-stop-legacy").PrimaryIdentifier)
	publish(nil, a, b)
	a.PrimaryName = "HIGH STREET"
	publish([]string{"B"}, a, b)
	require.Contains(t, lookup("tmr-stop-legacy").AlternativeNames, "HIGH STREET")
	var state linkedStopChangeState
	require.NoError(t, db.Collection("linked_stop_change_state").FindOne(ctx, bson.M{"_id": linkedStopChangeStateID}).Decode(&state))
	var revision linkedStopChangeRecord
	require.NoError(t, db.Collection(linkedStopChangeHistory).FindOne(ctx, bson.M{"_id": state.Revision}).Decode(&revision))
	require.False(t, revision.FullScan)
	require.Empty(t, revision.IDs)
	publish([]string{"B"}, b)
	require.Equal(t, "source-b", lookup(merged.PrimaryIdentifier).PrimaryIdentifier)
	publish(nil, b)
	require.Equal(t, "source-b", lookup("tmr-stop-legacy").PrimaryIdentifier)
	publish([]string{"B"}, a, b)
	b.Bearing = "S"
	publish([]string{"A", "B"}, a, b)
	require.ErrorIs(t, live.FindOne(ctx, bson.M{"otheridentifiers": "tmr-stop-legacy"}).Err(), mongo.ErrNoDocuments)
}

func BenchmarkDenseAmbiguousStops(b *testing.B) {
	const n = 1000
	var left, right [n]matchStop
	for i := range n {
		left[i] = fixtureStop(fmt.Sprint("a", i), "left", 0)
		right[i] = fixtureStop(fmt.Sprint("b", i), "right", 1)
		left[i].Bearing, right[i].Bearing = "N", "N"
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		p := stopPlan{exact: newIdentifierGroups(), proposed: newIdentifierGroups()}
		for i := range n {
			for j := range n {
				if err := p.consider(&left[i], &right[j]); err != nil {
					b.Fatal(err)
				}
			}
		}
		p.finish()
		if len(p.exact.groups) != 0 || len(p.edges) > 2*n {
			b.Fatal("dense group was not rejected within the per-stop limit")
		}
		b.ReportMetric(float64(len(p.edges)), "counters")
	}
}

func testInactiveMerge(t *testing.T, db *mongo.Database) {
	ctx := t.Context()
	a := fixtureStop("withdrawn", "naptan", 0)
	a.Active = false
	a.TransportTypes = []ctdf.TransportType{ctdf.TransportTypeRail}
	a.OtherIdentifiers = []string{"gb-tiploc-TEST"}
	marker := ctdf.Stop{PrimaryIdentifier: "travigo-internalmerge-corpus-test", OtherIdentifiers: []string{"gb-tiploc-TEST", "gb-stanox-12345"}}
	stage := stageFixture(t, db, a, marker)
	require.NoError(t, stage.FindOne(ctx, bson.M{"otheridentifiers": "withdrawn", "active": false}).Err())
	require.NoError(t, scanTransferCollection(ctx, stage, nil, func(s *ctdf.Stop) error { return fmt.Errorf("unexpected transfer stop %s", s.PrimaryIdentifier) }))
}

func testHistoricalSourceSets(t *testing.T, db *mongo.Database) {
	ctx := t.Context()
	live := db.Collection("stops")
	require.NoError(t, live.Drop(ctx))
	a, b, c, d := fixtureStop("north-a", "A", 0), fixtureStop("north-b", "B", 1), fixtureStop("north-c", "C", 2), fixtureStop("north-d", "D", 3)
	a.Bearing, b.Bearing, c.Bearing, d.Bearing = "N", "N", "N", "N"
	publish := func(rows ...any) {
		t.Helper()
		stage := stageFixture(t, db, rows...)
		require.NoError(t, copyLinkedStopsWithPublicationToken(ctx, stage, live.Name(), "test"))
	}
	owner := func(id string) string {
		t.Helper()
		var row ctdf.Stop
		err := live.FindOne(ctx, bson.M{"otheridentifiers": id}).Decode(&row)
		if err == mongo.ErrNoDocuments {
			return ""
		}
		require.NoError(t, err)
		return row.PrimaryIdentifier
	}
	publish(a, b)
	ab := owner("north-a")
	require.NotEmpty(t, ab)
	publish(b)
	publish(b)
	require.Equal(t, "north-b", owner(ab))
	a.Bearing = "S"
	publish(a, b)
	require.Empty(t, owner(ab), "returning opposite-direction source must invalidate the old ID")
	a.Bearing = "N"
	publish(a, b)
	publish(a, b, c)
	abc := owner("north-a")
	require.NotEmpty(t, abc)
	require.NotEqual(t, ab, abc)
	require.Equal(t, abc, owner(ab))
	c.Bearing = "S"
	publish(a, b, c, d)
	abd := owner("north-a")
	require.NotEmpty(t, abd)
	require.Equal(t, abd, owner(ab))
	require.Empty(t, owner(abc))
	publish(a, b, c, d)
	require.Equal(t, abd, owner(ab))
}
