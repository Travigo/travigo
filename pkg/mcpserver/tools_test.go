package mcpserver

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRegisterToolsInMemory(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	var gotOp string
	var gotPath map[string]string
	var gotQuery url.Values
	registerTools(server, func(_ context.Context, op string, path map[string]string, q url.Values) (*mcp.CallToolResult, error) {
		gotOp, gotPath, gotQuery = op, path, q
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Tools) != 11 {
		t.Fatalf("listed %d tools, want 11", len(listed.Tools))
	}
	if bad, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "stops_search", Arguments: map[string]any{}}); gotOp != "" || (err == nil && !bad.IsError) {
		t.Fatal("missing required stop search name was accepted")
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "stops_search", Arguments: map[string]any{"name": "King's Cross"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool returned error: %#v", res.Content)
	}
	if gotOp != "stops.search" || gotQuery.Get("name") != "King's Cross" || len(gotPath) != 0 {
		t.Fatalf("unexpected dispatch op=%q path=%v query=%v", gotOp, gotPath, gotQuery)
	}
	for _, mode := range []string{"Rail", "rail", "RAIL", "  rAiL\t", "Train", "RAILWAY"} {
		gotQuery = nil
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "stops_search", Arguments: map[string]any{
			"name": "Cambridge", "transport_type": []string{mode, " bus "},
		}})
		if err != nil || result.IsError || !slices.Equal(gotQuery["transport_type"], []string{"Rail", "Bus"}) {
			t.Fatalf("mode %q dispatched %v, result %v, err %v", mode, gotQuery, result, err)
		}
	}
	for _, mode := range []string{"hovercraft", "  "} {
		gotOp = ""
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "stops_search", Arguments: map[string]any{
			"name": "Cambridge", "transport_type": []string{"Rail", mode},
		}})
		if err != nil || !result.IsError || gotOp != "" || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "Rail") {
			t.Fatalf("mode %q should return supported values without dispatch, got %v, %v, %q", mode, result, err, gotOp)
		}
	}
	for name, op := range map[string]string{
		"stop_get": "stops.get", "stop_departures": "stops.departures", "stop_arrivals": "stops.arrivals",
		"service_get": "services.get", "operator_get": "operators.get", "journey_get": "journeys.get",
		"realtime_journey_get": "realtime_journeys.get", "stop_service_alerts": "service_alerts.stop",
		"matching_service_alerts": "service_alerts.matching", "journey_plan": "planner.plan",
	} {
		args := map[string]any{"id": "GB:1"}
		if name == "matching_service_alerts" {
			args = map[string]any{"identifiers": "GB:1,GB:2"}
		}
		if name == "journey_plan" {
			args = map[string]any{"origin": "GB:1", "destination": "GB:2"}
		}
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || result.IsError || gotOp != op {
			t.Fatalf("%s dispatch to %q: %v, %v", name, gotOp, result, err)
		}
		if name == "stop_departures" && (gotQuery.Get("count") != "5" || gotQuery.Get("view") != "compact") {
			t.Fatalf("board defaults %v", gotQuery)
		}
		for k, v := range args {
			if gotPath[k] != v {
				t.Errorf("%s path %v", name, gotPath)
			}
		}
	}
	for _, tool := range listed.Tools {
		if a := tool.Annotations; a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint || a.OpenWorldHint == nil || *a.OpenWorldHint {
			t.Errorf("tool %s missing read-only annotation", tool.Name)
		}
	}
}

func TestToolInputBoundsAndParameterMapping(t *testing.T) {
	tooBig := 101
	if _, _, err := (toolInput{Count: &tooBig}).values(); err == nil {
		t.Fatal("count over documented board limit accepted")
	}
	age := 121
	if _, _, err := (toolInput{FareAge: &age}).values(); err == nil {
		t.Fatal("fare age over documented maximum accepted")
	}
	if _, _, err := (toolInput{Order: "unknown"}).values(); err == nil {
		t.Fatal("unknown planner order accepted")
	}
	count := 5
	changes := 2
	fares := true
	const returnTime = "2026-12-30T17:00:00Z"
	path, q, err := (toolInput{ReturnDatetime: returnTime, Origin: "origin", Destination: "destination", Count: &count, MaxChanges: &changes, Order: "earliest", IncludeFares: &fares}).values()
	if err != nil {
		t.Fatal(err)
	}
	if path["origin"] != "origin" || path["destination"] != "destination" || q.Get("count") != "5" || q.Get("max_changes") != "2" || q.Get("order") != "earliest" || q.Get("include_fares") != "true" || q.Get("return_datetime") != returnTime {
		t.Fatalf("unexpected mapping path=%v query=%v", path, q)
	}
}

func TestStopModeCanonicalValues(t *testing.T) {
	for _, mode := range stopModes {
		_, q, err := (toolInput{TransportType: []string{strings.ToLower(mode) + ", Metro"}}).values()
		if err != nil || !slices.Equal(q["transport_type"], []string{mode, "Metro"}) {
			t.Errorf("mode %q produced %v, %v", mode, q, err)
		}
	}
}
