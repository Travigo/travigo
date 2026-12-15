package mcpserver

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/redis_client"
)

type accountSource struct{}

func (accountSource) GetName() string { return "test" }
func (accountSource) Supports() []reflect.Type {
	return []reflect.Type{reflect.TypeFor[ctdf.Stop](), reflect.TypeFor[ctdf.Journey]()}
}
func (accountSource) Lookup(q any) (any, error) {
	switch v := q.(type) {
	case query.Stop:
		return &ctdf.Stop{PrimaryIdentifier: v.Identifier, PrimaryName: "Cambridge"}, nil
	case query.Journey:
		return &ctdf.Journey{PrimaryIdentifier: v.PrimaryIdentifier, DestinationDisplay: "Ely"}, nil
	}
	return nil, nil
}

func TestPersonalTools(t *testing.T) {
	previous := dataaggregator.GlobalAggregator
	dataaggregator.GlobalAggregator = dataaggregator.Aggregator{}
	dataaggregator.GlobalAggregator.RegisterSource(accountSource{})
	store := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: store.Addr()})
	old := redis_client.AdmissionClient
	redis_client.AdmissionClient = client
	defer func() { dataaggregator.GlobalAggregator = previous; redis_client.AdmissionClient = old; client.Close() }()
	a := &auth{issuer: "https://auth.travigo.app/", resource: "https://mcp.example"}
	now := time.Now()
	store.SetTime(now)
	calls := 0
	dispatch := func(_ context.Context, sub, op, recordID string, body []byte) (int, []byte) {
		calls++
		require.Equal(t, "alice", sub)
		if strings.HasSuffix(op, "_list") {
			require.Nil(t, body)
			return 200, []byte("[]")
		}
		if strings.HasSuffix(op, "_delete") || strings.HasSuffix(op, "_update") {
			require.Equal(t, "entry", recordID)
		}
		if strings.HasSuffix(op, "_delete") {
			require.Nil(t, body)
			return 200, []byte("private")
		}
		var data map[string]any
		require.NoError(t, json.Unmarshal(body, &data))
		require.NotContains(t, data, "userid")
		switch op {
		case "saved_create", "saved_update":
			require.JSONEq(t, `{"Type":"Stop","ObjectIdentifier":"cbg"}`, string(body))
			return 200, []byte("private")
		case "commutes_create", "commutes_update":
			require.Equal(t, "ely", data["destinationRef"])
		case "notifications_create", "notifications_update":
			require.Equal(t, "cbg", data["values"].(map[string]any)["StopRef"])
		default:
			t.Errorf("unexpected operation %s", op)
		}
		return 201, []byte("private")
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	registerAccountTools(server, a, dispatch)
	call := func(scope, op string, args map[string]any) *mcp.CallToolResult {
		ctx := context.WithValue(t.Context(), identityContextKey{}, identity{"https://travigo.uk.auth0.com/", "alice", "transport:read " + scope})
		ct, st := mcp.NewInMemoryTransports()
		ss, err := server.Connect(ctx, st, nil)
		require.NoError(t, err)
		defer ss.Close()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
		require.NoError(t, err)
		defer cs.Close()
		list, err := cs.ListTools(ctx, nil)
		require.NoError(t, err)
		require.Len(t, list.Tools, 12)
		for _, tool := range list.Tools {
			require.Equal(t, strings.HasSuffix(tool.Name, "_list"), tool.Annotations.ReadOnlyHint)
			require.Equal(t, strings.HasSuffix(tool.Name, "_update") || strings.HasSuffix(tool.Name, "_delete"), *tool.Annotations.DestructiveHint)
		}
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: op, Arguments: args})
		if err != nil {
			require.Contains(t, err.Error(), "user_id")
			return toolFailure("invalid")
		}
		return result
	}
	for _, op := range []string{"saved_list", "commutes_list", "notifications_list"} {
		denied := call(personalCreate, op, map[string]any{})
		require.True(t, denied.IsError)
		require.Contains(t, denied.Meta, "mcp/www_authenticate")
		require.False(t, call(personalRead, op, map[string]any{}).IsError)
	}
	require.True(t, call(personalRead, "saved_list", map[string]any{"user_id": "bob"}).IsError)
	for op, args := range map[string]map[string]any{
		"saved_create":         {"kind": "Stop", "id": "cbg"},
		"commutes_create":      {"origin": "cbg", "destination": "ely", "name": "Work", "days": []string{"Monday"}, "arrive_by": "09:00", "return_at": "17:30"},
		"notifications_create": {"kind": "Stop", "id": "cbg", "days": []string{"Monday"}, "event": "ServiceAlertCreated", "alert_types": []string{"Delays"}},
	} {
		// Exercise each group with a replenished lookup bucket.
		now = now.Add(time.Minute)
		store.SetTime(now)
		require.True(t, call(personalRead, op, args).IsError)
		res := call(personalCreate, op, args)
		require.False(t, res.IsError, res.Content[0].(*mcp.TextContent).Text)
		require.JSONEq(t, `{"success":true}`, res.Content[0].(*mcp.TextContent).Text)
		group := strings.TrimSuffix(op, "_create")
		args["record_id"] = "entry"
		require.True(t, call(personalRead+" "+personalCreate+" "+personalDelete, group+"_update", args).IsError)
		result := call(personalUpdate, group+"_update", args)
		require.False(t, result.IsError, result.Content)
		require.JSONEq(t, `{"success":true}`, result.Content[0].(*mcp.TextContent).Text)
		target := map[string]any{"record_id": "entry"}
		require.True(t, call(personalRead+" "+personalCreate+" "+personalUpdate, group+"_delete", target).IsError)
		result = call(personalDelete, group+"_delete", target)
		require.False(t, result.IsError, result.Content)
		require.JSONEq(t, `{"success":true}`, result.Content[0].(*mcp.TextContent).Text)
	}
	require.Equal(t, 12, calls)
	for _, in := range []accountInput{
		{Kind: "Stop", ID: "cbg", Event: ctdf.EventTypeServiceAlertCreated},
		{Kind: "Stop", ID: "cbg", Event: ctdf.EventTypeRealtimeJourneyCancelled},
		{Kind: "Journey", ID: "j", Event: ctdf.EventTypeRealtimeJourneyPlatformSet, Stops: []string{"unknown"}},
	} {
		_, err := accountBody("notifications_create", in)
		require.Error(t, err)
	}
}
