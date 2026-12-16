package darwin

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestPushPortAssociationLifecycle(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	old := redis_client.Client
	redis_client.Client = client
	defer func() { redis_client.Client = old }()
	now := time.Now().UTC().Add(-time.Minute)
	frame := func(at time.Time, loc, cat, flags string) PushPortData {
		xml := fmt.Sprintf(`<Pport xmlns="http://www.hitachirail.com/rtti/PushPort/v19" ts="%s" version="19.0"><uR>
		<association tiploc="%s" category="%s" %s><main rid="main-rid" wta="23:59H"/><assoc rid="associated-rid" wtd="00:12" ptd="00:12"/></association>
		</uR></Pport>`, at.Format(time.RFC3339Nano), loc, cat, flags)
		p, err := ParseXMLFile(strings.NewReader(xml))
		if err != nil || len(p.Associations) != 1 || p.Associations[0].Main.WorkingArrival != "23:59H" ||
			p.Associations[0].Associated.PublicDeparture != "00:12" {
			t.Fatalf("could not parse %v: %+v", err, p)
		}
		return p
	}
	apply := func(at time.Time, loc, cat, flags string) {
		p := frame(at, loc, cat, flags)
		p.UpdateRealtimeJourneys(nil)
	}
	edges := func(rid string, at time.Time) map[string]darwinWorkingEdge {
		records, err := darwinWorkingAssociations(t.Context(), rid, at)
		if err != nil {
			t.Fatal(err)
		}
		byLoc := map[string]darwinWorkingEdge{}
		for _, record := range records {
			byLoc[record.TIPLOC] = record
		}
		return byLoc
	}
	// Edges arrive first; there need not be either run in Redis yet.
	apply(now, "CLCHSTR", "NP", "")
	for _, rid := range []string{"main-rid", "associated-rid"} {
		if got := edges(rid, now); len(got) != 1 || got["CLCHSTR"].Removed {
			t.Fatalf("%s: %+v", rid, got)
		}
	}
	date := now.Format(ctdf.YearMonthDayFormat)
	tomorrow := now.AddDate(0, 0, 1).Format(ctdf.YearMonthDayFormat)
	from := realtimestore.WorkingRun{Ref: "main-ref", Date: date}
	to := realtimestore.WorkingRun{Ref: "next-ref", Date: tomorrow}
	read := func(run realtimestore.WorkingRun) []realtimestore.WorkingFactForRun {
		facts, err := realtimestore.WorkingFactsForRun(t.Context(), run, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return facts
	}
	if len(read(from)) != 0 {
		t.Fatal("invented a canonical mapping")
	}
	// Late next-day identity arrives first. It projects a pending previous
	// direction without guessing a calendar day from either RID.
	if err := saveDarwinWorkingIdentity(t.Context(), "associated-rid", "B12345", tomorrow, to.Ref, now, time.Now()); err != nil {
		t.Fatal(err)
	}
	if facts := read(to); len(facts) != 1 || facts[0].Next || facts[0].Other.Ref != "" {
		t.Fatalf("bad pending inverse: %+v", facts)
	}
	if err := saveDarwinWorkingIdentity(t.Context(), "main-rid", "A12345", date, from.Ref, now.Add(time.Second), time.Now()); err != nil {
		t.Fatal(err)
	}
	if facts := read(from); len(facts) != 1 || !facts[0].Next || facts[0].Other != to {
		t.Fatalf("wrong exact next-day projection: %+v", facts)
	}
	if facts := read(to); len(facts) != 1 || facts[0].Next || facts[0].Other != from {
		t.Fatalf("wrong inverse: %+v", facts)
	}
	if err := saveDarwinWorkingIdentity(t.Context(), "main-rid", "A12345", date, "stale-ref", now.Add(-time.Second), time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(read(realtimestore.WorkingRun{Ref: "stale-ref", Date: date})) != 0 {
		t.Fatal("stale remapping replaced dated run")
	}
	apply(now, "CLCHSTR", "NP", "")
	apply(now, "OTHER", "NP", "")
	apply(now, "JOIN", "JJ", "")
	newer := now.Add(time.Second)
	apply(newer, "CLCHSTR", "NP", `isCancelled="1"`)
	apply(now, "CLCHSTR", "NP", "")
	apply(newer, "CLCHSTR", "NP", "") // equal timestamp cannot undo cancellation
	for _, rid := range []string{"main-rid", "associated-rid"} {
		if got := edges(rid, newer); len(got) != 2 || !got["CLCHSTR"].Removed || got["OTHER"].Removed {
			t.Fatalf("out of order or wrong location: %+v", got)
		}
	}
	apply(newer.Add(time.Second), "CLCHSTR", "NP", "")
	if got := edges("associated-rid", newer.Add(time.Second)); got["CLCHSTR"].Removed {
		t.Fatal("could not reinstate working")
	}
	apply(newer.Add(2*time.Second), "CLCHSTR", "NP", `isDeleted="true"`)
	if got := edges("main-rid", newer.Add(2*time.Second)); !got["CLCHSTR"].Removed {
		t.Fatal("deletion was not retained")
	}
	if facts := read(from); len(facts) != 2 || !slices.ContainsFunc(facts, func(f realtimestore.WorkingFactForRun) bool {
		return f.Other == to && f.Next && f.Withdrawn && f.Location == "CLCHSTR"
	}) {
		t.Fatalf("tombstone did not reach canonical lookup: %+v", facts)
	}

	if got := edges("main-rid", now.Add(4*24*time.Hour)); len(got) != 0 {
		t.Fatalf("expired edges returned: %+v", got)
	}
}

func TestTruncatedDarwinAssociationFrameFails(t *testing.T) {
	p, err := ParseXMLFile(strings.NewReader(`<Pport><uR><association category="NP" tiploc="ELYY"><main rid="a"/><assoc rid="b"/></association>`))
	if err == nil || len(p.Associations) > 0 {
		t.Fatal("partial frame should not apply")
	}
}

func TestPushPortAssociationTimestampInBritishSummerTime(t *testing.T) {
	p, err := ParseXMLFile(strings.NewReader(`<Pport ts="2026-07-03T11:00:37.5"><uR><association category="NP" tiploc="ELYY"><main rid="a"/><assoc rid="b"/></association></uR></Pport>`))
	if err != nil || len(p.Associations) != 1 || p.GeneratedAt.UTC().Format(time.RFC3339Nano) != "2026-07-03T10:00:37.5Z" {
		t.Fatalf("unexpected timestamp: %s %v", p.GeneratedAt, err)
	}
}
