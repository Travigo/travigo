package realtimestore

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestWorkingFactsOrderIndexAndProviderIsolation(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	old := redis_client.Client
	redis_client.Client = client
	defer func() { redis_client.Client = old }()
	now := time.Now().UTC()
	a := WorkingRun{"a", "2026-12-16"}
	b := WorkingRun{"b", "2026-12-17"}
	c := WorkingRun{"c", "2026-12-17"}
	put := func(f WorkingFact) {
		t.Helper()
		if err := SaveWorkingFact(t.Context(), f, now); err != nil {
			t.Fatal(err)
		}
	}
	get := func(r WorkingRun) []WorkingFactForRun {
		t.Helper()
		rows, err := WorkingFactsForRun(t.Context(), r, now)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	f := WorkingFact{Provider: "rail-one", SourceID: "same-id", Location: "location", From: a, To: b, ObservedAt: now.Add(-time.Second), ValidUntil: now.Add(time.Hour)}
	put(f)
	if rows := get(a); len(rows) != 1 || !rows[0].Next || rows[0].Other != b {
		t.Fatalf("bad forward edge: %+v", rows)
	}
	if rows := get(b); len(rows) != 1 || rows[0].Next || rows[0].Other != a {
		t.Fatalf("bad inverse: %+v", rows)
	}
	if rows := get(WorkingRun{a.Ref, b.Date}); len(rows) != 0 {
		t.Fatalf("other date leaked: %+v", rows)
	}
	// Mapping correction on the same feed assertion repairs old reverse index.
	f.To = c
	f.ProjectionToVersion = now
	put(f)
	if rows := get(b); len(rows) != 0 {
		t.Fatalf("stale reverse edge: %+v", rows)
	}
	if rows := get(c); len(rows) != 1 || rows[0].Other != a {
		t.Fatalf("bad corrected inverse: %+v", rows)
	}

	withdrawal := f
	withdrawal.To = WorkingRun{} // a late deletion can reuse a prior proven pair
	withdrawal.Withdrawn = true
	put(withdrawal)
	put(f) // removal wins a same-timestamp replay
	if rows := get(a); len(rows) != 1 || !rows[0].Withdrawn || rows[0].Other != c {
		t.Fatalf("bad removal: %+v", rows)
	}
	contradiction := f
	contradiction.Provider = "rail-two"
	put(contradiction)
	if rows := get(a); len(rows) != 1 || rows[0].Other.Ref != "" || rows[0].Withdrawn {
		t.Fatalf("provider conflict must abstain: %+v", rows)
	}
	withdrawal.ObservedAt = now
	withdrawal.Withdrawn = false
	withdrawal.To = c
	put(withdrawal)
	if rows := get(a); len(rows) != 1 || rows[0].Other != c || rows[0].Withdrawn {
		t.Fatalf("agreed reinstate: %+v", rows)
	}

	// Expire the individual fact even if unrelated entries refreshed the hash.
	server.FastForward(2 * time.Hour)
	rows, err := WorkingFactsForRun(t.Context(), a, now.Add(2*time.Hour))
	if err != nil || len(rows) != 0 {
		t.Fatalf("expired facts returned: %v %+v", err, rows)
	}
}
