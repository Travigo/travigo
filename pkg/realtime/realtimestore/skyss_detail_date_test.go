package realtimestore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestFindCurrentForSkyssJourneyOnOperatingDate(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	old := redis_client.Client
	redis_client.Client = client
	t.Cleanup(func() { redis_client.Client = old; _ = client.Close() })

	now := time.Now().UTC()
	base := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	const id = "no-entur-gtfs-schedule-journey-SKY:ServiceJourney:bus"
	journey := &ctdf.Journey{PrimaryIdentifier: id, Calls: []ctdf.JourneyCall{
		{StopRef: "a", Start: true}, {StopRef: "b", End: true},
	}}
	for i := 0; i < 2; i++ {
		date := base.AddDate(0, 0, i)
		live := &ctdf.RealtimeJourney{
			PrimaryIdentifier: fmt.Sprintf(ctdf.RealtimeJourneyIDFormat, date.Format(ctdf.YearMonthDayFormat), id),
			JourneyRunDate:    date, Journey: journey, Cancelled: i == 0, ModificationDateTime: now,
		}
		if err := SaveRealtimeJourney(ctx, live); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		date := base.AddDate(0, 0, i)
		live, err := FindCurrentForJourneyOn(ctx, id, date)
		if err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			if live != nil {
				t.Fatalf("missing date substituted another day's run: %+v", live)
			}
		} else if live == nil || live.JourneyRunDate.Format(ctdf.YearMonthDayFormat) != date.Format(ctdf.YearMonthDayFormat) || live.Cancelled != (i == 0) {
			t.Fatalf("incorrect result for %s: %+v", date, live)
		}
	}
}
