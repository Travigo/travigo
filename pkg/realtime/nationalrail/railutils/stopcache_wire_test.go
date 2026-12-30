package railutils

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func fixtureRailStop() *ctdf.Stop {
	zero := 0
	booking := false
	access := &ctdf.AccessibilityProfile{
		WheelchairAccess: ctdf.AccessibilityStatusPartial, WheelchairBookingRequired: &booking,
		NumberOfSteps: &zero, Ramp: ctdf.AccessibilityStatusYes, Note: "Step-free after 08:00",
	}
	return &ctdf.Stop{
		PrimaryIdentifier: "gb-stop", OtherIdentifiers: []string{"gb-tiploc-TEST", "gb-stanox-12345"},
		CreationDateTime: time.Date(2026, 7, 1, 11, 25, 0, 250, time.FixedZone("fixture", 19800)),
		DataSource:       &ctdf.DataSourceReference{OriginalFormat: "fixture", ProviderID: "provider", ProviderName: "Provider", DatasetID: "dataset", Timestamp: "v1", FareLeaseOwner: "not-cached"},
		PrimaryName:      "Ély", Descriptor: "railway station", Website: "https://example.com", LocationType: "Station", PlatformCode: "2",
		WheelchairBoarding: "yes", Accessibility: access, Timezone: "Europe/London",
		AccessibilityPathways: []ctdf.AccessibilityPathway{{
			Identifier: "lift", FromStopRef: "entrance", ToStopRef: "platform", Mode: ctdf.AccessibilityPathwayElevator,
			Bidirectional: true, LengthMetres: 8, TraversalTimeSeconds: 15, StairCount: 0, MaximumSlope: .01, MinimumWidthMetres: 1.1,
			SignpostedAs: "Platform 2", ReversedSignpostedAs: "Exit",
		}},
		TransportTypes: []ctdf.TransportType{ctdf.TransportTypeRail}, Active: true,
		Location:     &ctdf.Location{Type: "Point", Coordinates: []float64{0.264, 52.391}},
		Services:     []*ctdf.Service{},
		Associations: []*ctdf.Association{nil, {Type: "group", AssociatedIdentifier: "interchange"}},
		Platforms:    []*ctdf.StopPlatform{nil, {PrimaryIdentifier: "p2", PrimaryName: "2", Location: &ctdf.Location{Type: "Point", Coordinates: []float64{}}, Accessibility: access}},
		Entrances:    []*ctdf.StopEntrance{{PrimaryIdentifier: "e1", PrimaryName: "Exit", Location: &ctdf.Location{Type: "Point"}}, nil},
	}
}

func setupRailStopRedis(t *testing.T) (*miniredis.Miniredis, *StopCache) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	original := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() {
		redis_client.Client = original
		_ = client.Close()
	})
	cache := &StopCache{}
	cache.Setup()
	return server, cache
}

func TestRailStopCacheMixedFormatsAreEquivalent(t *testing.T) {
	server, cache := setupRailStopRedis(t)
	stop := fixtureRailStop()
	legacyBytes, err := json.Marshal(stop)
	if err != nil {
		t.Fatal(err)
	}
	legacy := string(legacyBytes)
	binary, err := encodeRailStopCache(stop)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid([]byte(legacy)) || !strings.HasPrefix(binary, railStopHeader) || json.Valid([]byte(binary)) {
		t.Fatal("expected JSON and generated MessagePack wire formats")
	}
	for key, raw := range map[string]string{"legacy": legacy, "binary": binary, "negative": missingRailStop, "corrupt": railStopHeader + "\xc1", "invalid-legacy": "{"} {
		if err := cache.Cache.Set(t.Context(), key, raw); err != nil {
			t.Fatal(err)
		}
	}
	server.FastForward(23 * time.Minute)
	for _, key := range []string{"legacy", "binary"} {
		actual, err := json.Marshal(cache.Get(key))
		if err != nil || !bytes.Equal(actual, []byte(legacy)) {
			t.Fatalf("%s value has changed JSON-visible stop fields: %s, %v; want %s", key, actual, err, legacy)
		}
		if server.TTL(key) != 67*time.Minute {
			t.Fatalf("read refreshed %s TTL: %s", key, server.TTL(key))
		}
	}
	for _, key := range []string{"negative", "corrupt", "invalid-legacy"} {
		if cache.Get(key) != nil || server.TTL(key) != 67*time.Minute {
			t.Fatalf("reading %s changed miss behavior or TTL", key)
		}
	}
	if raw, err := server.Get("negative"); err != nil || raw != missingRailStop {
		t.Fatalf("negative sentinel changed: %q %v", raw, err)
	}
}

func TestRailStopCacheColdReadsPreserveBindingAndPolicy(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("cold stop lookup", func(mt *mtest.T) {
		server, cache := setupRailStopRedis(mt.T)
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		namespace := mt.DB.Name() + ".stops"
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch, bson.D{{Key: "primaryidentifier", Value: "stop"}, {Key: "primaryname", Value: "Platform"}}),
			mtest.CreateCursorResponse(0, namespace, mtest.FirstBatch),
		)
		if got := cache.Get("gb-tiploc-TEST"); got == nil || got.PrimaryIdentifier != "stop" {
			mt.Fatalf("miss no longer reads MongoDB: %+v", got)
		}
		if raw, err := server.Get("gb-tiploc-TEST"); err != nil || !strings.HasPrefix(raw, railStopHeader) {
			mt.Fatalf("cold writer did not store MessagePack: %q, %v", raw, err)
		}
		if got := cache.Get("gb-tiploc-MISSING"); got != nil {
			mt.Fatalf("unexpected stop on Mongo not-found: %+v", got)
		}
		for _, alias := range []string{"gb-tiploc-TEST", "gb-tiploc-MISSING"} {
			if ttl := server.TTL(alias); ttl != 90*time.Minute {
				mt.Fatalf("cold cache TTL for %s is %s", alias, ttl)
			}
		}
		if raw, err := server.Get("gb-tiploc-MISSING"); raw != missingRailStop || err != nil {
			mt.Fatalf("old N/A sentinel changed: %q, %v", raw, err)
		}
	})
}

func TestRailStopExpandedCoverage(t *testing.T) {
	zero := time.Date(2025, 1, 1, 12, 21, 0, 4, time.FixedZone("fixture", -5*3600))
	populated := fixtureRailStop()
	populated.Services = []*ctdf.Service{nil, {PrimaryIdentifier: "extra", CreationDateTime: zero, OtherIdentifiers: []string{}, Routes: []ctdf.Route{{Origin: "start", Destination: "end"}}, StopNameOverrides: map[string]string{}, DataSource: populated.DataSource}}
	populated.PrimaryName = "invalid\xffUTF-8"
	raw, err := encodeRailStopCache(populated)
	if err != nil || !strings.HasPrefix(raw, railStopWithServicesHeader) {
		t.Fatalf("expanded encode: %v", err)
	}
	got, _ := json.Marshal(decodeRailStopCache(raw))
	legacy, _ := json.Marshal(populated)
	var legacyStop ctdf.Stop
	if err := json.Unmarshal(legacy, &legacyStop); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(&legacyStop)
	if !bytes.Equal(want, got) {
		t.Fatalf("changed stop: %s != %s", got, want)
	}
	populated.AccessibilityPathways[0].LengthMetres = math.Inf(1)
	if _, err = encodeRailStopCache(populated); err == nil {
		t.Fatal("invalid numeric accepted")
	}
}

func TestRailStopAssessmentRoundTrip(t *testing.T) {
	one := 1
	for _, services := range []bool{false, true} {
		stop := fixtureRailStop()
		header := railStopWithAccessHeader
		if services {
			stop.Services = []*ctdf.Service{{PrimaryIdentifier: "service"}}
			header = railStopWithAccessServicesHeader
		}
		// Keep the two assessments distinct and include a nil platform.
		stop.Accessibility = &ctdf.AccessibilityProfile{
			WheelchairAccess: "no", AssistanceOperatorRef: "DEMO", AssistanceBookingPhoneNumber: "01632960000",
			AssistanceTimes: []ctdf.AssistanceDay{
				{Days: []string{"Saturday"}, Timebands: []ctdf.AssistanceTimeband{{StartTime: "21:00:00", EndTime: "01:00:00", DayOffset: &one}}},
				{BankHolidays: []string{"AllBankHolidays"}},
			},
		}
		platform := stop.Platforms[1].Accessibility
		platform.HighFloor = "no"
		platform.HoistOperatingRadius = "1.23"
		platform.RampBearingCapacity = "300"
		platform.SuitableFor = []string{"wheelchair", "walkingFrame"}

		binary, err := encodeRailStopCache(stop)
		if err != nil || !strings.HasPrefix(binary, header) {
			t.Fatalf("encode extended stop: %v", err)
		}
		want, err := json.Marshal(stop)
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(decodeRailStopCache(binary))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("lost stop or platform details: %s (%v), want %s", got, err, want)
		}
		if decodeRailStopCache(railStopFamily) != nil {
			t.Fatal("accepted stop without a version")
		}
		if decodeRailStopCache(railStopFamily+"\xff"+binary[len(header):]) != nil {
			t.Fatal("accepted an unknown stop version")
		}
		if decodeRailStopCache(binary[:len(binary)-1]) != nil {
			t.Fatal("accepted incomplete stop details")
		}
	}
}
