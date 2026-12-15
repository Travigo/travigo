package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/validator"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestNewAuthRequiresHTTPSMCPResource(t *testing.T) {
	for _, resource := range []string{"http://mcp.example.com/mcp", "https://mcp.example.com/", "https://mcp.example.com/mcp/", "https://mcp.example.com/mcp?x=1"} {
		if _, err := newAuth("tenant.auth0.com", resource); err == nil {
			t.Errorf("newAuth accepted %q", resource)
		}
	}
	a, err := newAuth("tenant.auth0.com", "https://mcp.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if a.issuer != "https://tenant.auth0.com/" {
		t.Fatalf("issuer = %q", a.issuer)
	}
}

func TestProtectedResourceMetadata(t *testing.T) {
	a := &auth{issuer: "https://tenant.auth0.com/", resource: "https://mcp.example.com"}
	r := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil)
	w := httptest.NewRecorder()
	a.metadata(w, r)
	var got struct {
		Resource               string   `json:"resource"`
		AuthorizationServers   []string `json:"authorization_servers"`
		BearerMethodsSupported []string `json:"bearer_methods_supported"`
		ScopesSupported        []string `json:"scopes_supported"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Resource != a.resource || len(got.AuthorizationServers) != 1 || got.AuthorizationServers[0] != a.issuer || len(got.BearerMethodsSupported) != 1 || got.BearerMethodsSupported[0] != "header" || !slices.Equal(got.ScopesSupported, []string{"transport:read", "personal:read", "personal:create", "personal:update", "personal:delete"}) {
		t.Fatalf("unexpected metadata: %+v", got)
	}
}

func TestProtectValidatesHumanScopeAndContextKey(t *testing.T) {
	now := time.Now()
	claims := &validator.ValidatedClaims{RegisteredClaims: validator.RegisteredClaims{Issuer: "https://tenant.auth0.com/", Subject: "auth0|person", Expiry: now.Add(time.Hour).Unix()}, CustomClaims: &customClaims{Scope: "openid transport:read"}}
	a := &auth{issuer: "https://tenant.auth0.com/", resource: "https://mcp.example.com", validate: func(context.Context, string) (*validator.ValidatedClaims, error) { return claims, nil }}
	called := false
	h := a.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if got := userKey(r.Context()); got == "" {
			t.Error("expected hashed identity key")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set("Authorization", "Bearer signed-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !called || w.Code != http.StatusNoContent {
		t.Fatalf("handler called=%v status=%d", called, w.Code)
	}
}

func TestProtectRejectsInvalidClaimsAndMissingScope(t *testing.T) {
	base := func() *validator.ValidatedClaims {
		return &validator.ValidatedClaims{RegisteredClaims: validator.RegisteredClaims{Issuer: "https://tenant.auth0.com/", Subject: "auth0|person", Expiry: time.Now().Add(time.Hour).Unix()}, CustomClaims: &customClaims{Scope: "transport:read"}}
	}
	tests := []struct {
		name   string
		claims *validator.ValidatedClaims
		want   int
	}{
		{"missing token expiry", func() *validator.ValidatedClaims { c := base(); c.RegisteredClaims.Expiry = 0; return c }(), http.StatusUnauthorized},
		{"expired", func() *validator.ValidatedClaims {
			c := base()
			c.RegisteredClaims.Expiry = time.Now().Add(-2 * time.Minute).Unix()
			return c
		}(), http.StatusUnauthorized},
		{"machine subject", func() *validator.ValidatedClaims {
			c := base()
			c.RegisteredClaims.Subject = "service@clients"
			return c
		}(), http.StatusUnauthorized},
		{"missing scope", func() *validator.ValidatedClaims {
			c := base()
			c.CustomClaims = &customClaims{Scope: "openid"}
			return c
		}(), http.StatusForbidden},
		{"client credentials", func() *validator.ValidatedClaims {
			c := base()
			c.CustomClaims = &customClaims{Scope: "transport:read", GrantType: "client-credentials"}
			return c
		}(), http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &auth{issuer: "https://tenant.auth0.com/", resource: "https://mcp.example.com", validate: func(context.Context, string) (*validator.ValidatedClaims, error) { return tt.claims, nil }}
			h := a.protect(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("protected handler called") }))
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.Header.Set("Authorization", "Bearer token")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tt.want, w.Body.String())
			}
			if w.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("missing WWW-Authenticate")
			}
		})
	}
}

func TestProtectMissingBearerChallengesResourceMetadata(t *testing.T) {
	a := &auth{resource: "https://mcp.example.com"}
	w := httptest.NewRecorder()
	a.protect(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d", w.Code)
	}
	if got := w.Header().Get("WWW-Authenticate"); got == "" || !strings.Contains(got, "resource_metadata=\"https://mcp.example.com/.well-known/oauth-protected-resource\"") {
		t.Fatalf("challenge=%q", got)
	}
}

func TestUserKeyIsStableAndIssuerScoped(t *testing.T) {
	ctx := context.WithValue(context.Background(), identityContextKey{}, identity{"https://issuer/", "user", "transport:read"})
	key := userKey(ctx)
	if key == "" || key != userKey(ctx) {
		t.Fatal("key should be stable and nonempty")
	}
	other := context.WithValue(context.Background(), identityContextKey{}, identity{"https://other/", "user", "transport:read"})
	if userKey(other) == key {
		t.Fatal("different issuers must produce different keys")
	}
	if userKey(context.Background()) != "" {
		t.Fatal("missing identity should have no key")
	}
}

func TestSignedAccessTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	a, err := authWithKeys("https://tenant.example/", "https://mcp.example", func(context.Context) (any, error) { return &key.PublicKey, nil })
	require.NoError(t, err)
	h := a.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, tc := range []struct {
		issuer, audience string
		status           int
	}{
		{a.issuer, a.resource, 204},
		{a.issuer, "https://api.travigo.app", 401},
		{"https://different.example/", a.resource, 401},
	} {
		token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": tc.issuer, "sub": "auth0|person", "aud": tc.audience, "exp": time.Now().Add(time.Hour).Unix(), "scope": "transport:read",
		}).SignedString(key)
		require.NoError(t, err)
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		require.Equal(t, tc.status, w.Code)
	}
}

func TestMigratingTravigoIssuerPreservesQuotaKeyAndPersonalScope(t *testing.T) {
	const branded = "https://auth.travigo.app/"
	const legacy = "https://travigo.uk.auth0.com/"
	subject := "auth0|person"
	getKey := func(issuer string) string {
		return userKey(context.WithValue(t.Context(), identityContextKey{}, identity{issuer, subject, "transport:read"}))
	}
	require.Equal(t, getKey(legacy), getKey(branded))
	for _, issuer := range []string{branded, legacy} {
		a := &auth{issuer: issuer}
		require.True(t, a.acceptsIssuer(branded))
		require.True(t, a.acceptsIssuer(legacy))
		require.False(t, a.acceptsIssuer("https://auth.travigo.app.example/"))
		require.False(t, a.acceptsIssuer("https://auth.travigo.app"))
	}
	a, err := newAuth("auth.travigo.app", "https://mcp.travigo.app")
	require.NoError(t, err)
	w := httptest.NewRecorder()
	a.metadata(w, nil)
	require.Contains(t, w.Body.String(), branded)
	require.NotContains(t, w.Body.String(), legacy)
	require.Contains(t, w.Body.String(), "https://mcp.travigo.app")
}
