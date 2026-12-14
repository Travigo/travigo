package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/auth0/go-jwt-middleware/v2/validator"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/redis_client"
)

func TestStreamableHTTP(t *testing.T) {
	store := miniredis.RunT(t)
	old := redis_client.AdmissionClient
	client := redis.NewClient(&redis.Options{Addr: store.Addr()})
	redis_client.AdmissionClient = client
	defer func() { client.Close(); redis_client.AdmissionClient = old }()
	a := &auth{issuer: "https://tenant.example/", resource: "https://mcp.example"}
	a.validate = func(context.Context, string) (*validator.ValidatedClaims, error) {
		return &validator.ValidatedClaims{RegisteredClaims: validator.RegisteredClaims{Issuer: a.issuer, Subject: "auth0|test", Expiry: time.Now().Add(time.Hour).Unix()}, CustomClaims: &customClaims{Scope: "transport:read"}}, nil
	}
	h := newHandler(a, transportQuery(func(ctx context.Context, op string, path map[string]string, q url.Values) (int, []byte) {
		if userKey(ctx) == "" || op != "stops.search" || q.Get("name") != "Waterloo" {
			return 500, nil
		}
		return 200, []byte(`[{"name":"Waterloo"}]`)
	}))
	request := func(path, body, token, origin string) *httptest.ResponseRecorder {
		method := "POST"
		if body == "" {
			method = "GET"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{"/healthz", "/.well-known/oauth-protected-resource"} {
		require.Equal(t, 200, request(path, "", "", "").Code)
	}
	require.Equal(t, 404, request("/core/stops/search", "", "", "").Code)
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"test","version":"1"},"capabilities":{}}}`
	list := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	call := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"stops_search","arguments":{"name":"Waterloo"}}}`
	for _, body := range []string{initialize, list, call} {
		w := request("/", body, "", "")
		require.Equal(t, 401, w.Code)
		require.Contains(t, w.Header().Get("WWW-Authenticate"), "resource_metadata")
		require.Equal(t, 403, request("/", body, "test", "https://untrusted.example").Code)
	}
	require.Empty(t, store.Keys())
	for _, pair := range [][2]string{{initialize, "serverInfo"}, {list, "stops_search"}, {call, "Waterloo"}} {
		w := request("/", pair[0], "test", "")
		require.Equal(t, 200, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), pair[1])
	}
	privateCall := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"saved_list","arguments":{}}}`
	denied := request("/", privateCall, "test", "")
	require.Contains(t, denied.Body.String(), "mcp/www_authenticate")
	require.Contains(t, denied.Body.String(), "personal:read")
	require.NotContains(t, denied.Body.String(), "auth0|test")
	require.Len(t, store.Keys(), 2)
	redis_client.AdmissionClient = nil
	require.Contains(t, request("/", call, "test", "").Body.String(), "temporarily unavailable")
}

func TestTransportErrors(t *testing.T) {
	for _, status := range []int{200, 400, 404, 500} {
		result := transportResult(status, []byte("internal database details"))
		require.True(t, result.IsError)
		require.NotContains(t, result.Content[0].(*mcp.TextContent).Text, "database")
	}
	require.True(t, transportResult(http.StatusOK, make([]byte, 513<<10)).IsError)
}
