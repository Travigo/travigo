package routes

import (
	"bytes"
	"image/png"
	"io"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func previewRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	server := miniredis.RunT(t)
	client, admission := redis_client.Client, redis_client.AdmissionClient
	r := redis.NewClient(&redis.Options{Addr: server.Addr(), ContextTimeoutEnabled: true})
	redis_client.Client, redis_client.AdmissionClient = r, r
	t.Cleanup(func() { r.Close(); redis_client.Client, redis_client.AdmissionClient = client, admission })
	return server
}

func TestPreviewBoardSnapshot(t *testing.T) {
	server := previewRedis(t)
	old := dataaggregator.GlobalAggregator
	t.Cleanup(func() { dataaggregator.GlobalAggregator = old })
	var queries []query.DepartureBoard
	dataaggregator.GlobalAggregator = dataaggregator.Aggregator{}
	item := &ctdf.DepartureBoard{Time: time.Date(2027, 1, 1, 15, 45, 0, 0, time.UTC), DestinationDisplay: "Cambridge"}
	dataaggregator.GlobalAggregator.RegisterSource(boardTestSource{stop: &ctdf.Stop{PrimaryName: "A & B <script>", Timezone: "UTC"}, queries: &queries, items: []*ctdf.DepartureBoard{item}})
	app := fiber.New()
	app.Get("/internal/preview/meta", PreviewMeta)
	app.Get("/core/preview/image.png", PreviewImage)
	get := func(path, uri string) []byte {
		t.Helper()
		target := "/core/preview/" + path
		if path == "meta" {
			target = "/internal/preview/meta"
		}
		req := httptest.NewRequest("GET", target, nil)
		req.Header.Set("X-Travigo-URI", uri)
		res, e := app.Test(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%d %s", res.StatusCode, data)
		}
		return data
	}
	uri := "/stops/GB%2F1/?board=arrivals&token=private&share="
	meta := string(get("meta", uri+"202701011500"))
	if !strings.Contains(meta, "https://travigo.app/stops/GB%2F1?") || strings.Contains(meta, "<script>") || strings.Contains(meta, "private") || !strings.Contains(meta, "A &amp; B") || !strings.Contains(meta, "202701011500") || !strings.Contains(meta, "Cambridge") {
		t.Fatal(meta)
	}
	if len(queries) != 1 || queries[0].Type != ctdf.BoardTypeArrival {
		t.Fatal(queries)
	}
	item.DestinationDisplay = "Norwich"
	if !bytes.Contains(get("meta", strings.Replace(uri, "/?", "?", 1)+"202701011502"), []byte("Cambridge")) || len(queries) != 1 {
		t.Fatal("share bucket bypassed board cache")
	}
	server.FastForward(31 * time.Second)
	if !bytes.Contains(get("meta", uri+"202701011504"), []byte("Norwich")) || len(queries) != 2 {
		t.Fatal("board did not refresh")
	}
	path := regexp.MustCompile(`image.png\?v=[a-f0-9]{32}`).FindString(meta)
	data := get(path, "")
	img, e := png.Decode(bytes.NewReader(data))
	if e != nil || img.Bounds().Dx() != 1200 || img.Bounds().Dy() != 630 {
		t.Fatal("invalid PNG", e)
	}
	if !bytes.Equal(data, get(path, "")) || len(queries) != 2 {
		t.Fatal("image was not pinned to original snapshot")
	}
}

func TestPreviewPrivacy(t *testing.T) {
	for _, raw := range []string{"/account", "/journeys/a/b", "/operators/group/a/b", "/planner/search?origin=1,2&destination=A", "/planner/search?origin=A&destination=B&originType=location", "//example.com/stops/A", "https://example.com/stops/A", "/admin/importer"} {
		if _, _, _, ok := previewPath(raw); ok {
			t.Errorf("accepted %q", raw)
		}
	}
}

func previewTestJourney() *ctdf.Journey {
	return &ctdf.Journey{PrimaryIdentifier: "trip", Operator: &ctdf.Operator{}, Service: &ctdf.Service{}, DepartureTimezone: "UTC", Calls: []ctdf.JourneyCall{
		{StopRef: "A", Stop: &ctdf.Stop{PrimaryName: "Alpha"}, Start: true, Departure: ctdf.ServiceTimeAt(23, 20, 0), Outgoing: &ctdf.JourneyLeg{}},
		{StopRef: "B", Stop: &ctdf.Stop{PrimaryName: "Bravo"}, Arrival: ctdf.ServiceTimeAt(23, 39, 0), Departure: ctdf.ServiceTimeAt(23, 40, 0), Outgoing: &ctdf.JourneyLeg{}},
		{StopRef: "C", Stop: &ctdf.Stop{PrimaryName: "Charlie"}, Arrival: ctdf.ServiceTimeAt(0, 10, 0), End: true},
	}}
}
func TestPreviewJourney(t *testing.T) {
	day := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	j := previewTestJourney()
	rt := &ctdf.RealtimeJourney{ModificationDateTime: day, Stops: map[string]*ctdf.RealtimeJourneyStops{}}
	rt.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "C", JourneyStopIndex: 2, ArrivalTime: day.Add(24*time.Hour + 15*time.Minute)})
	q := url.Values{"from": {"B"}, "to": {"C"}, "board": {"1"}, "alight": {"2"}}
	card, ttl := journeyCard(j, rt, day, q, day, false)
	if card.Description() != "This service is expected to arrive at 00:15 on Sat 2 Jan, 5 min late." {
		t.Fatal(card.Description())
	}
	if !strings.Contains(card.Title, "Bravo") || card.Rows[1].Text != "5 min late" || card.Rows[2].Label != "00:15" || ttl != time.Minute {
		t.Fatal(card)
	}
	rt.Cancelled = true
	card, _ = journeyCard(j, rt, day, q, day, false)
	if card.Rows[1].Text != "Cancelled" || card.Description() != "This service on Fri 1 Jan has been cancelled." {
		t.Fatal(card)
	}
	past, _ := journeyCard(j, nil, day, q, day.Add(27*time.Hour), false)
	if past.LiveUpdates || past.Title == "" {
		t.Fatalf("past journey: %+v", past)
	}
	_, ttl = journeyCard(j, nil, day, q, day, false)
	if ttl != time.Hour {
		t.Fatal(ttl)
	}
	_, ttl = journeyCard(j, nil, day, q, day.Add(48*time.Hour), false)
	if ttl != 24*time.Hour {
		t.Fatal(ttl)
	}
}

func TestPreviewSelectedCalls(t *testing.T) {
	j := previewTestJourney()
	j.Calls[1].Stop.PrimaryIdentifier = "parent"
	for _, tc := range []struct {
		raw         string
		first, last int
	}{
		{"from=parent&board=1", 1, 2},
		{"to=B&alight=1", 0, 1},
		{"board=1&alight=2&schedule=" + journeyperformance.ScheduleFingerprint(j), 1, 2},
		{"board=1&alight=2&schedule=stale", -1, -1},
		{"from=B&board=0", 1, 2},
	} {
		_, _, q, ok := previewPath("/journeys/trip?" + tc.raw)
		a, b := previewLeg(j, q)
		if !ok || a != tc.first || b != tc.last {
			t.Errorf("%s got %d to %d", tc.raw, a, b)
		}
	}
	j.Calls[0].StopRef = "B"
	a, _ := previewLeg(j, url.Values{"from": {"B"}, "board": {"1"}})
	if a != 1 {
		t.Fatal("wrong repeated stop", a)
	}
	j.Calls[1].Activity = []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivitySetdown}
	if a, _ := previewLeg(j, url.Values{"board": {"1"}}); a != -1 {
		t.Fatal("cannot board at setdown-only call")
	}
}

func TestPreviewLiveCalls(t *testing.T) {
	day := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	now := day.Add(23*time.Hour + 38*time.Minute)
	j := previewTestJourney()
	rt := &ctdf.RealtimeJourney{ModificationDateTime: now, ActivelyTracked: true, NextStopIndex: 1, NextStopRef: "B"}
	next := &ctdf.RealtimeJourneyStops{StopRef: "B", JourneyStopIndex: 1, DepartureTime: now.Add(7 * time.Minute), Platform: "4"}
	rt.SetRealtimeStop(next)
	rt.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "C", JourneyStopIndex: 2, ArrivalTime: day.Add(24*time.Hour + 10*time.Minute)})
	card, _ := journeyCard(j, rt, day, url.Values{"from": {"B"}, "board": {"1"}}, now, false)
	if !strings.HasPrefix(card.Title, "23:45") || card.Rows[0].Label != "23:45" || card.Rows[0].Detail != "Platform 4" || !strings.Contains(card.Subtitle, "23:40") {
		t.Fatal(card)
	}
	card, _ = journeyCard(j, rt, day, nil, now, false)
	if !card.ShowProgress {
		t.Fatal("missing live progress")
	}
	next.Cancelled = true
	card, _ = journeyCard(j, rt, day, nil, now, false)
	if card.ShowProgress {
		t.Fatal("progress to cancelled stop")
	}
	next.Cancelled = false
	rt.ActivelyTracked = false
	card, _ = journeyCard(j, rt, day, nil, now, false)
	if card.ShowProgress {
		t.Fatal("inactive progress")
	}
	rt.ActivelyTracked = true
	old := now.Add(-6 * time.Minute)
	rt.Reliability = ctdf.RealtimeJourneyReliabilityLocationWithTrack
	rt.VehicleLocationObservedAt = &old
	card, _ = journeyCard(j, rt, day, nil, now, false)
	if card.ShowProgress || card.Rows[1].Text != "Timetable only" || card.Rows[1].Detail != "" {
		t.Fatal(card)
	}
	rt.Reliability = ctdf.RealtimeJourneyReliabilityExternalProvided
	rt.ModificationDateTime = old
	if _, fresh := previewFreshness(rt, now); !fresh {
		t.Fatal("provider default timeout")
	}
}

type previewSource struct {
	journey  *ctdf.Journey
	plans    *ctdf.JourneyPlanResults
	search   query.JourneyPlan
	searches int
}

func (*previewSource) GetName() string { return "preview test" }
func (*previewSource) Supports() []reflect.Type {
	return []reflect.Type{reflect.TypeOf(ctdf.Journey{}), reflect.TypeOf(ctdf.Stop{}), reflect.TypeOf(ctdf.JourneyPlanResults{})}
}
func (s *previewSource) Lookup(v any) (any, error) {
	switch q := v.(type) {
	case query.Journey:
		return s.journey, nil
	case query.Stop:
		return &ctdf.Stop{PrimaryName: q.Identifier, Timezone: "UTC"}, nil
	case query.JourneyPlan:
		s.searches++
		s.search = q
		return s.plans, nil
	}
	panic("unexpected query")
}
func usePreviewSource(t *testing.T, s *previewSource) {
	old := dataaggregator.GlobalAggregator
	t.Cleanup(func() { dataaggregator.GlobalAggregator = old })
	dataaggregator.GlobalAggregator = dataaggregator.Aggregator{}
	dataaggregator.GlobalAggregator.RegisterSource(s)
}

func TestPreviewCalendarAndAlert(t *testing.T) {
	j := previewTestJourney()
	j.Availability = &ctdf.Availability{Match: []ctdf.AvailabilityRule{{Type: ctdf.AvailabilityDayOfWeek, Value: "Friday"}}}
	usePreviewSource(t, &previewSource{journey: j})
	previewRedis(t)
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("only Friday runs and its dated alert cancels it", func(mt *mtest.T) {
		prev := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = prev })
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch, bson.D{{Key: "matchedidentifiers", Value: bson.A{"DAYINSTANCEOF:2027-01-01:trip"}}}))
		app := fiber.New()
		app.Get("/internal/preview/meta", PreviewMeta)
		app.Get("/core/preview/image.png", PreviewImage)
		for _, date := range []string{"2027-01-03", "2027-01-01"} {
			req := httptest.NewRequest("GET", "/internal/preview/meta", nil)
			req.Header.Set("X-Travigo-URI", "/journeys/trip?date="+date)
			res, err := app.Test(req)
			if err != nil {
				mt.Fatal(err)
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if date == "2027-01-03" && res.StatusCode == 200 || date == "2027-01-01" && !bytes.Contains(b, []byte(`property="og:description" content="This service on Fri 1 Jan has been cancelled."`)) {
				mt.Fatalf("%s: %s", date, b)
			}
		}
	})
}

func TestPreviewPlannerConstraints(t *testing.T) {
	now := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	plan := func(hours int) ctdf.JourneyPlan {
		start := now.Add(time.Duration(hours) * time.Hour)
		return ctdf.JourneyPlan{StartTime: start, ArrivalTime: start.Add(time.Hour)}
	}
	s := &previewSource{plans: &ctdf.JourneyPlanResults{
		JourneyPlans: []ctdf.JourneyPlan{plan(0), plan(1)}, ReturnJourneyPlans: []ctdf.JourneyPlan{plan(5)},
		RoundTrips: []ctdf.RoundTrip{{OutwardIndex: 0, ReturnIndex: 0}, {OutwardIndex: 1, ReturnIndex: 0}},
	}}
	usePreviewSource(t, s)
	_, _, q, _ := previewPath("/planner/search?origin=A&destination=B&timeMode=arrive&datetime=2027-01-01T11:30:00Z&readyAfter=2027-01-01T09:30:00Z")
	card := plannerCard(t.Context(), q, now)
	if s.search.MaxExpandedLabels != 50000 || !strings.Contains(card.Subtitle, "10:00") || s.search.ArrivalByDateTime.IsZero() {
		t.Fatal(card)
	}
	q.Set("returnDatetime", "2027-01-01T15:00:00Z")
	q.Set("returnMode", "arrive")
	card = plannerCard(t.Context(), q, now)
	if !s.search.ReturnArrivalBy.Equal(now.Add(6*time.Hour)) || len(card.Rows) != 2 || !strings.Contains(card.Rows[0].Text, "10:00") || !strings.Contains(card.Rows[1].Text, "14:00") {
		t.Fatal(card)
	}
	q.Set("returnMode", "depart")
	q.Set("returnDatetime", "2027-01-01T14:00:00Z")
	s.plans.RoundTrips = s.plans.RoundTrips[:1]
	card = plannerCard(t.Context(), q, now)
	if !s.search.ReturnDateTime.Equal(now.Add(5*time.Hour)) || len(card.Rows) != 0 {
		t.Fatal("no eligible pair", card)
	}
}

func TestPreviewEncodedIDs(t *testing.T) {
	for _, tc := range []struct{ raw, kind, id string }{
		{"/journeys/train%2F123/?date=2027-01-01", "journeys", "train/123"},
		{"/services/a%2F", "services", "a/"},
		{"/operators/group%2Fa/", "operators", "group/a"},
		{"/operators/group/a%2Fb/", "operator_groups", "a/b"},
	} {
		kind, id, _, ok := previewPath(tc.raw)
		if !ok || kind != tc.kind || id != tc.id {
			t.Errorf("%s got %s %s", tc.raw, kind, id)
		}
	}
}

func TestPreviewAdmissionAndDeadline(t *testing.T) {
	server := previewRedis(t)
	server.SetTime(time.Now())
	s := &previewSource{plans: &ctdf.JourneyPlanResults{}}
	usePreviewSource(t, s)
	app := fiber.New()
	app.Get("/internal/preview/meta", PreviewMeta)
	for _, tc := range []struct {
		dest string
		want int
	}{{"B", 200}, {"C", 200}, {"D", 429}, {"B", 200}} {
		req := httptest.NewRequest("GET", "/internal/preview/meta", nil)
		req.Header.Set("X-Travigo-URI", "/planner/search?origin=A&destination="+tc.dest)
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Fatalf("destination %s got %d want %d", tc.dest, res.StatusCode, tc.want)
		}
	}
	if s.searches != 2 {
		t.Fatalf("got %d planner calls, want two cache misses", s.searches)
	}
	deadline, ok := s.search.Context.Deadline()
	if !ok || time.Until(deadline) > 2200*time.Millisecond || s.search.Context.Err() == nil {
		t.Fatal("expected bounded request context released after lookup")
	}
}

func TestBoardPreviewLocalDates(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	loc := time.FixedZone("UTC+1", 3600)
	first := time.Date(2027, 1, 1, 23, 1, 0, 0, time.UTC)
	rows := []*ctdf.DepartureBoard{{Time: first, DestinationDisplay: "Cambridge", Journey: &ctdf.Journey{Service: &ctdf.Service{ServiceName: "13A", BrandColour: "#16283F"}}}, {Time: first.Add(24 * time.Hour)}}
	card := boardPreview("Departures", "Railway Station", rows, now, now, loc)
	if !card.LiveUpdates || card.Subtitle != "Departures · Sat 2 Jan 2027" || card.Rows[0].Day != "" || card.Rows[1].Day != "Sun 3 Jan" || card.Rows[0].Colour != "#16283F" || !strings.Contains(card.Description(), "00:01 13A service to Cambridge") {
		t.Fatalf("%+v", card)
	}
}

func TestOperatorPreviewHidesRegionIdentifiers(t *testing.T) {
	op := &ctdf.Operator{OtherIdentifiers: []string{"gb-noc-SCCM"}, PrimaryName: "Stagecoach East", TransportType: ctdf.TransportTypeBus, Regions: []string{"UK:REGION:EASTANGLIA"}}
	card := operatorPreview(op)
	if card.Mark != "stagecoach" || card.Title != op.PrimaryName || strings.Contains(card.Description(), "REGION") || card.Subtitle != "Bus" {
		t.Fatalf("%+v", card)
	}
}

func TestPreviewSharedNetworkMark(t *testing.T) {
	now := time.Now()
	item := &ctdf.DepartureBoard{Time: now, Journey: &ctdf.Journey{Service: &ctdf.Service{BrandIcon: "/icons/national-rail.svg"}}}
	rows := []*ctdf.DepartureBoard{item, item}
	if c := boardPreview("Departures", "Cambridge", rows, now, now, time.UTC); c.Mark != "national-rail" {
		t.Fatal(c.Mark)
	}
	rows = append(rows, &ctdf.DepartureBoard{Time: now})
	if c := boardPreview("Departures", "Cambridge", rows, now, now, time.UTC); c.Mark != "" {
		t.Fatal("mixed board should not imply one network")
	}
}

func TestJourneyPreviewCaption(t *testing.T) {
	day := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	j := previewTestJourney()
	j.Operator.PrimaryName = "Great Northern"
	j.Service.ServiceName = "Great Northern"
	j.Calls[1].Departure = ctdf.ServiceTimeAt(18, 7, 0)
	j.Calls[1].Arrival = ctdf.ServiceTimeAt(18, 6, 0)
	j.Calls[0].Departure = ctdf.ServiceTimeAt(17, 30, 0)
	j.Calls[2].Arrival = ctdf.ServiceTimeAt(19, 2, 0)
	now := day.Add(17*time.Hour + 58*time.Minute)
	rt := &ctdf.RealtimeJourney{ModificationDateTime: now}
	rt.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "B", JourneyStopIndex: 1, Platform: "8", DepartureTime: day.Add(18*time.Hour + 9*time.Minute)})
	rt.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "C", JourneyStopIndex: 2, ArrivalTime: day.Add(19*time.Hour + 2*time.Minute)})
	card, _ := journeyCard(j, rt, day, url.Values{"from": {"B"}, "board": {"1"}}, now, false)
	if !card.LiveUpdates || card.Title != "18:09 Bravo → Charlie" || card.Description() != "The Great Northern service from platform 8 is due to arrive on time at 19:02 on Fri 1 Jan." {
		t.Fatalf("%s / %s", card.Title, card.Description())
	}
}
