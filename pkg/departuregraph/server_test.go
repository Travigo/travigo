package departuregraph

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestClientQueriesGraphService(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{Enabled: true})
	httpClient := &http.Client{Transport: handlerTransport{handler: NewServer(graph).Handler()}}
	client := NewClient("http://departure-graph", httpClient)
	journeys, err := client.JourneysForStop(context.Background(), &ctdf.Stop{
		PrimaryIdentifier: "stop-a",
		OtherIdentifiers:  []string{"alias-a"},
	}, serviceDate)
	if err != nil {
		t.Fatalf("query graph service: %v", err)
	}
	if len(journeys) != 1 {
		t.Fatalf("journeys = %d, want 1", len(journeys))
	}
	assertMaterializedJourney(t, journeys[0])
	if loader.stopLoads != 1 {
		t.Fatalf("service stop loads = %d, want 1", loader.stopLoads)
	}
	journeys, err = client.JourneysForStopWindow(
		context.Background(),
		&ctdf.Stop{PrimaryIdentifier: "stop-a"},
		serviceDate,
		serviceDate.Add(25*time.Hour+6*time.Minute),
		1,
	)
	if err != nil {
		t.Fatalf("query graph service window: %v", err)
	}
	if len(journeys) != 0 {
		t.Fatalf("windowed journeys = %d, want 0", len(journeys))
	}
}

func TestClientGraphWindowPreservesClockChangeOrigin(t *testing.T) {
	location, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	serviceDate := time.Date(2026, 10, 25, 0, 0, 0, 0, location)
	clock := time.Date(0, 1, 1, 1, 30, 0, 0, time.UTC)
	journey := testJourney()
	journey.Calls = ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "stop-a", DestinationStopRef: "stop-b", OriginDepartureTime: clock, DestinationArrivalTime: clock.Add(time.Minute)})
	graph := New(&fakeLoader{journeys: []*ctdf.Journey{journey}}, Config{Enabled: true})
	client := NewClient("http://departure-graph", &http.Client{Transport: handlerTransport{handler: NewServer(graph).Handler()}})
	for _, test := range []struct {
		instant string
		want    int
	}{
		{"2026-10-25T00:45:00Z", 1},
		{"2026-10-25T01:45:00Z", 0},
	} {
		instant, err := time.Parse(time.RFC3339, test.instant)
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.JourneysForStopWindow(context.Background(), &ctdf.Stop{PrimaryIdentifier: "stop-a"}, serviceDate, instant.In(location), 10)
		if err != nil || len(got) != test.want {
			t.Fatalf("%s: got %d journeys, err %v; want %d", test.instant, len(got), err, test.want)
		}
	}
}

func TestStatsEndpointReportsRequestsLookupsAndMemory(t *testing.T) {
	serviceDate := time.Date(2026, time.August, 10, 0, 0, 0, 0, time.UTC)
	loader := &fakeLoader{journeys: []*ctdf.Journey{testJourney()}}
	graph := New(loader, Config{Enabled: true})
	server := NewServer(graph)
	httpClient := &http.Client{Transport: handlerTransport{handler: server.Handler()}}
	client := NewClient("http://departure-graph", httpClient)
	stop := &ctdf.Stop{PrimaryIdentifier: "stop-a"}
	for index := 0; index < 2; index++ {
		if _, err := client.JourneysForStop(context.Background(), stop, serviceDate); err != nil {
			t.Fatalf("query graph service: %v", err)
		}
		if index == 0 {
			waitForStopComplete(t, graph, stop, serviceDate)
		}
	}
	invalidRequest, err := http.NewRequest(http.MethodPost, "http://departure-graph/v1/departures", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	invalidResponse, err := httpClient.Do(invalidRequest)
	if err != nil {
		t.Fatalf("query invalid departure request: %v", err)
	}
	invalidResponse.Body.Close()
	if invalidResponse.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid request status = %d, want 400", invalidResponse.StatusCode)
	}

	request, err := http.NewRequest(http.MethodGet, "http://departure-graph/v1/stats", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		t.Fatalf("query stats: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read stats: %v", err)
	}
	var stats ServiceStats
	if err := json.Unmarshal(body, &stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("decode stats fields: %v", err)
	}
	for _, field := range []string{"Strings", "Journeys", "Paths", "DepartureBuckets", "ArrivalBuckets", "CompleteStops", "CompleteDays"} {
		if _, exists := fields[field]; !exists {
			t.Errorf("legacy stats field %q is missing", field)
		}
	}
	if stats.Requests.Total != 3 || stats.Requests.Completed != 3 || stats.Requests.Failed != 1 || stats.Requests.CompletedLastMinute != 3 || stats.Requests.FailuresLastMinute != 1 {
		t.Fatalf("unexpected request stats: %#v", stats.Requests)
	}
	if stats.Requests.RequestsPerSecondLastMinute <= 0 || stats.Requests.AverageLatencyMillis < 0 {
		t.Fatalf("missing request performance stats: %#v", stats.Requests)
	}
	if stats.DepartureRequests.Total != 3 || stats.DepartureRequests.Failed != 1 || stats.PlanRequests.Total != 0 {
		t.Fatalf("unexpected per-endpoint request stats: departures=%#v plans=%#v", stats.DepartureRequests, stats.PlanRequests)
	}
	if stats.Lookups.Total != 2 || stats.Lookups.Hits != 1 || stats.Lookups.Misses != 1 || stats.Lookups.LazyFills != 1 {
		t.Fatalf("unexpected lookup stats: %#v", stats.Lookups)
	}
	if stats.Lookups.HitRate != 0.5 {
		t.Fatalf("hit rate = %f, want 0.5", stats.Lookups.HitRate)
	}
	if stats.Memory.HeapAllocBytes == 0 || stats.Memory.RuntimeSysBytes == 0 || stats.Memory.Goroutines == 0 {
		t.Fatalf("missing memory stats: %#v", stats.Memory)
	}
}

func TestClientReturnsServiceErrors(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "graph unavailable", http.StatusServiceUnavailable)
	})

	client := NewClient("http://departure-graph", &http.Client{Transport: handlerTransport{handler: handler}})
	_, err := client.JourneysForStop(context.Background(), &ctdf.Stop{PrimaryIdentifier: "stop-a"}, time.Now())
	if err == nil {
		t.Fatal("expected graph service error")
	}
	_, err = client.Plan(context.Background(), PlanRequest{OriginRefs: []string{"stop-a"}, DestinationRefs: []string{"stop-b"}})
	if !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("plan service error = %v", err)
	}
}

func TestLiveEndpointIsIndependentFromGraphReadiness(t *testing.T) {
	graph := New(&fakeLoader{}, Config{Enabled: true})
	handler := NewServer(graph).Handler()

	live := httptest.NewRecorder()
	handler.ServeHTTP(live, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if live.Code != http.StatusOK {
		t.Fatalf("live status = %d, want 200", live.Code)
	}

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusServiceUnavailable {
		t.Fatalf("building health status = %d, want 503", health.Code)
	}

	data := graph.current.Load()
	if err := data.loadTopology(context.Background(), planningTopologyLoader{stops: []*ctdf.Stop{{PrimaryIdentifier: "stop"}}}); err != nil {
		t.Fatal(err)
	}
	data.mu.Lock()
	data.TopologyReady = true
	data.StaticRoutingReady = true
	data.CompleteDays[makeDayKey(time.Now())] = true
	data.mu.Unlock()
	health = httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK {
		t.Fatalf("ready health status = %d, want 200", health.Code)
	}
}

func TestReadinessUsesLiveDeparturesDuringGraphBuild(t *testing.T) {
	graph := New(newVersionedTestLoader(), Config{Enabled: true})
	server := NewServer(graph)
	handler := server.Handler()
	check := func(want int) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if response.Code != want {
			t.Fatalf("ready status = %d, want %d", response.Code, want)
		}
	}
	check(http.StatusServiceUnavailable)
	server.liveReady = func(context.Context) error { return nil }
	check(http.StatusOK)
	server.liveReady = func(context.Context) error { return errors.New("database unavailable") }
	check(http.StatusServiceUnavailable)

	data := graph.current.Load()
	data.mu.Lock()
	defer data.mu.Unlock()
	date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	journeys, err := graph.JourneysForStop(context.Background(), &ctdf.Stop{PrimaryIdentifier: "stop-a"}, date)
	if err != nil || len(journeys) != 2 {
		t.Fatalf("live board during graph update = %+v, %v", journeys, err)
	}
	if _, err := graph.Plan(context.Background(), PlanRequest{}); !errors.Is(err, ErrGraphNotReady) {
		t.Fatalf("plan during graph update = %v", err)
	}
}

type handlerTransport struct {
	handler http.Handler
}

func (transport handlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response := httptest.NewRecorder()
	transport.handler.ServeHTTP(response, request)
	return response.Result(), nil
}
