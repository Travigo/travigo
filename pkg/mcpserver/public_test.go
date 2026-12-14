package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublicMCPPages(t *testing.T) {
	for _, token := range []string{"", "challenge-123"} {
		t.Setenv("OPENAI_APPS_CHALLENGE", token)
		mux := http.NewServeMux()
		registerPublicPages(mux)
		for _, path := range []string{"/about", "/privacy", "/terms", "/support"} {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
			require.Equal(t, 200, w.Code)
			require.Equal(t, "no-transform", w.Header().Get("Cache-Control"))
			require.Contains(t, w.Body.String(), "Aaron Claydon")
			require.Contains(t, w.Body.String(), "Travigo")
			require.NotContains(t, w.Body.String(), "challenge-123")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/.well-known/openai-apps-challenge", nil))
		if token == "" {
			require.Equal(t, 404, w.Code)
		} else {
			require.Equal(t, 200, w.Code)
			require.Equal(t, token, w.Body.String())
		}
	}
}
