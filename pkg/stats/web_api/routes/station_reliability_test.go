package routes

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/database"
	jp "github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestStationBuckets(t *testing.T) {
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set TRAVIGO_TEST_MONGODB_URI")
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database(fmt.Sprintf("station_test_%d", time.Now().UnixNano()))
	defer db.Drop(ctx)
	old := database.Instance
	database.Instance = &database.MongoInstance{Client: client, Database: db}
	defer func() { database.Instance = old }()
	at := time.Date(2025, 6, 30, 23, 0, 0, 0, time.UTC)
	sample := func(delay int, source string) *jp.StopTime {
		return &jp.StopTime{ScheduledAt: at, ActualAt: at.Add(time.Duration(delay) * time.Second), DelaySeconds: float64(delay), EvidenceClass: source}
	}
	run := jp.RunPerformance{RunID: "r", ServiceID: "bus", ServiceDate: "2025-06-30", BaselineScheduleFingerprint: "base", ObservedStops: map[string]jp.ObservedStop{
		"a": {StopRef: "platform", ScheduleFingerprint: "base", Arrival: sample(300, jp.EvidenceGPS), Departure: sample(-61, jp.EvidenceProviderActual)},
		"b": {StopRef: "station", CallIndex: 3, ScheduleFingerprint: "base", Departure: sample(-60, jp.EvidenceProviderActual)},
		"c": {StopRef: "station", CallIndex: 3, ScheduleFingerprint: "revised", Departure: sample(100, jp.EvidenceProviderActual)},
		"d": {StopRef: "other", ScheduleFingerprint: "base", Arrival: sample(0, jp.EvidenceGPS)},
	}}
	if _, err := db.Collection(jp.CollectionName).InsertOne(ctx, run); err != nil {
		t.Fatal(err)
	}
	rows, err := stationBuckets(ctx, []string{"station", "platform"}, []string{"bus"}, "2025-06-29", "2025-07-01", time.FixedZone("local", 3600))
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows %+v %v", rows, err)
	}
	for _, row := range rows {
		if row.Hour != 0 || row.Day != "Tuesday" || row.OnTime != 1 || !(row.Event == "departure" && row.Samples == 2 && row.Evidence == jp.EvidenceProviderActual || row.Event == "arrival" && row.Samples == 1 && row.Evidence == jp.EvidenceGPS) {
			t.Errorf("bucket %+v", row)
		}
	}
}

func TestHistoricalStationServices(t *testing.T) {
	server := miniredis.RunT(t)
	old := redis_client.Client
	redis_client.Client = redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { redis_client.Client.Close(); redis_client.Client = old }()
	ctx := context.Background()
	if err := redis_client.Client.ZAdd(ctx, jp.ObservedServicesKey("platform"), redis.Z{Score: float64(time.Now().Unix() + 500), Member: "withdrawn"}, redis.Z{Score: 1, Member: "expired"}).Err(); err != nil {
		t.Fatal(err)
	}
	refs, err := observedServices(ctx, []string{"station", "platform"})
	if err != nil || len(refs["platform"]) != 1 || refs["platform"][0] != "withdrawn" {
		t.Fatalf("services %v %v", refs, err)
	}
}

// Exercise a busy station without relying on the HTTP response cache.
func BenchmarkBusyStation(b *testing.B) {
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		b.Skip("set TRAVIGO_TEST_MONGODB_URI")
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		b.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database(fmt.Sprintf("station_bench_%d", time.Now().UnixNano()))
	defer db.Drop(ctx)
	old := database.Instance
	database.Instance = &database.MongoInstance{Client: client, Database: db}
	defer func() { database.Instance = old }()
	if err := database.EnsureRealtimeJourneyPerformanceIndexes(ctx); err != nil {
		b.Fatal(err)
	}
	var services []string
	at := time.Date(2025, 6, 24, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 40; i++ {
		id := fmt.Sprint(i)
		services = append(services, id)
		var docs []any
		for j := 0; j < 300; j++ {
			day := at.AddDate(0, 0, j%6)
			calls := map[string]jp.ObservedStop{}
			for k := 0; k < 20; k++ {
				calls[fmt.Sprint(k)] = jp.ObservedStop{StopRef: fmt.Sprintf("stop%d", k), CallIndex: k, ScheduleFingerprint: "base", Departure: &jp.StopTime{ScheduledAt: day, ActualAt: day, EvidenceClass: jp.EvidenceProviderActual}}
			}
			docs = append(docs, jp.RunPerformance{RunID: fmt.Sprintf("%s-%d", id, j), ServiceID: id, ServiceDate: day.Format(time.DateOnly), BaselineScheduleFingerprint: "base", ObservedStops: calls, ExpiresAt: time.Now().Add(time.Hour)})
		}
		if _, err := db.Collection(jp.CollectionName).InsertMany(ctx, docs); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for range b.N {
		rows, err := stationBuckets(ctx, []string{"stop5"}, services, "2025-06-24", "2025-06-30", time.UTC)
		if err != nil || len(rows) != 6 || rows[0].Samples != 2000 {
			b.Fatalf("%v %v", rows, err)
		}
	}
	b.StopTimer()
}
