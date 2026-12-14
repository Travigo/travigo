package stats

import (
	"testing"
	"time"
)

func TestAggregateCoverage(t *testing.T) {
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, missing := range []bool{false, true} {
		got, err := aggregateCoverage(end, 3, func(date time.Time) (int64, int64, bool, error) {
			switch date.Day() {
			case 30:
				return 1, 1, true, nil
			case 31:
				return 0, 0, false, nil
			case 1:
				return 9, 2, !missing, nil
			default:
				t.Fatalf("unexpected date %v", date)
				return 0, 0, false, nil
			}
		})
		if err != nil || got.StartDate != "2025-12-30" || got.Date != "2026-01-01" || got.ScheduledJourneys != 10 {
			t.Fatalf("%+v %v", got, err)
		}
		if missing {
			if got.Percentage != nil || got.TrackedJourneys != nil {
				t.Fatal("reported partial coverage")
			}
		} else if got.Percentage == nil || *got.Percentage != 30 || got.TrackedJourneys == nil || *got.TrackedJourneys != 3 {
			t.Fatalf("expected 3/10, got %+v", got)
		}
	}
}
