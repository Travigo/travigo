package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/travigo/travigo/pkg/developerapi"
)

type queryFunc func(context.Context, string, map[string]string, url.Values) (*mcp.CallToolResult, error)
type transportFunc func(context.Context, string, map[string]string, url.Values) (int, []byte)

func transportQuery(transport transportFunc) queryFunc {
	return func(ctx context.Context, operation string, params map[string]string, query url.Values) (*mcp.CallToolResult, error) {
		release, retry, err := developerapi.AdmitMCP(userKey(ctx), operation)
		if err != nil {
			return toolFailure("Transport queries are temporarily unavailable."), nil
		}
		if retry > 0 {
			return toolFailure(fmt.Sprintf("Rate limit reached. Retry in %d seconds.", retry)), nil
		}
		defer release()
		ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		status, body := transport(ctx, operation, params, query)
		return transportResult(status, body), nil
	}
}

func toolFailure(message string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}}}
}

func transportResult(status int, body []byte) *mcp.CallToolResult {
	switch status {
	case 400, 422:
		return toolFailure("Invalid transport query. Check identifiers and options.")
	case 404:
		return toolFailure("No matching transport data found.")
	case 200:
		if len(body) > 512<<10 {
			return toolFailure("Result too large. Narrow the search, reduce the count or select a smaller view.")
		}
		if json.Valid(body) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}
		}
	}
	return toolFailure("Transport data is temporarily unavailable.")
}

func newHandler(a *auth, query queryFunc) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "travigo", Version: "1.0.0"}, nil)
	registerTools(server, query)
	endpoint := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 64 << 10, PropagateRequestCancellation: true,
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", a.metadata)

	protected := a.protect(endpoint)
	origin := a.resource
	mux.HandleFunc("/{$}", func(w http.ResponseWriter, r *http.Request) {
		if origins := r.Header.Values("Origin"); len(origins) > 0 && (len(origins) != 1 || origins[0] != origin) {
			http.Error(w, "Forbidden origin", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		protected.ServeHTTP(w, r)
	})
	return mux
}
