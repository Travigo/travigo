package journeyperformance

import (
	"go.mongodb.org/mongo-driver/bson"
	"testing"
	"time"
)

func TestArrivalSelection(t *testing.T) {
	at := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		class     string
		replaces  []string
		clock, op string
	}{
		{EvidenceForecast, nil, "recordedat", "$lt"},
		{EvidenceGPS, []string{EvidenceForecast}, "actualat", "$gt"},
		{EvidenceAtStop, []string{EvidenceForecast, EvidenceGPS}, "actualat", "$gt"},
	} {
		conditions := evidenceConditions("arrival", StopTime{EvidenceClass: tc.class, ActualAt: at, RecordedAt: at})
		seen := map[string]bool{}
		for _, raw := range conditions {
			clause := raw.(bson.M)
			class, _ := clause["arrival.evidenceclass"].(string)
			if class == "" {
				if clause["arrival"] == nil {
					t.Fatal("unrestricted overwrite")
				}
				continue
			}
			if class == tc.class {
				if clause["arrival."+tc.clock].(bson.M)[tc.op] != at {
					t.Fatalf("incorrect ordering %v", clause)
				}
			} else {
				seen[class] = true
			}
		}
		if len(seen) != len(tc.replaces) {
			t.Fatalf("%s replaces %v", tc.class, seen)
		}
		for _, class := range tc.replaces {
			if !seen[class] {
				t.Fatalf("%s should replace %s", tc.class, class)
			}
		}
	}
}
