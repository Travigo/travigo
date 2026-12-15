package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/validator"
	"github.com/travigo/travigo/pkg/authissuer"
)

type customClaims struct {
	Scope     string `json:"scope"`
	GrantType string `json:"gty"`
}

func (customClaims) Validate(context.Context) error { return nil }

type auth struct {
	issuer   string
	resource string
	validate func(context.Context, string) (*validator.ValidatedClaims, error)
}

type identity struct{ issuer, subject, scope string }
type identityContextKey struct{}

// newAuth configures an Auth0 RS256 validator for the MCP resource.
func newAuth(domain, resource string) (*auth, error) {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return nil, errors.New("Auth0 domain is required")
	}
	issuerURL, err := url.Parse("https://" + strings.TrimSuffix(domain, "/") + "/")
	if err != nil || issuerURL.Host == "" || issuerURL.Scheme != "https" || issuerURL.User != nil || issuerURL.RawQuery != "" || issuerURL.Fragment != "" || issuerURL.Path != "/" {
		return nil, fmt.Errorf("invalid Auth0 domain %q", domain)
	}
	resourceURL, err := url.Parse(resource)
	if err != nil || resourceURL.Scheme != "https" || resourceURL.Host == "" || resourceURL.User != nil || resourceURL.RawQuery != "" || resourceURL.Fragment != "" || resource != "https://"+resourceURL.Host {
		return nil, fmt.Errorf("MCP resource must be an HTTPS origin without a trailing slash")
	}

	validate, err := authissuer.NewValidator(issuerURL.Host, []string{resource}, func() validator.CustomClaims { return &customClaims{} })
	if err != nil {
		return nil, fmt.Errorf("configure MCP token validator: %w", err)
	}
	return &auth{
		issuer: validate.Issuer(), resource: resource,
		validate: func(ctx context.Context, token string) (*validator.ValidatedClaims, error) {
			claims, err := validate.ValidateToken(ctx, token)
			if err != nil {
				return nil, err
			}
			return claims.(*validator.ValidatedClaims), nil
		},
	}, nil
}

func authWithKeys(issuer, resource string, keys func(context.Context) (any, error)) (*auth, error) {
	jwtValidator, err := validator.New(
		keys,
		validator.RS256,
		issuer,
		[]string{resource},
		validator.WithCustomClaims(func() validator.CustomClaims { return &customClaims{} }),
		validator.WithAllowedClockSkew(time.Minute),
	)
	if err != nil {
		return nil, fmt.Errorf("configure MCP token validator: %w", err)
	}
	return &auth{
		issuer: issuer, resource: resource,
		validate: func(ctx context.Context, token string) (*validator.ValidatedClaims, error) {
			claims, err := jwtValidator.ValidateToken(ctx, token)
			if err != nil {
				return nil, err
			}
			return claims.(*validator.ValidatedClaims), nil
		},
	}, nil
}

func (a *auth) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		challenge := `Bearer resource_metadata="` + a.resourceMetadataURL() + `", scope="transport:read"`
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		token = strings.TrimSpace(token)
		if len(r.Header.Values("Authorization")) != 1 || !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "A bearer token is required", http.StatusUnauthorized)
			return
		}
		claims, err := a.validate(r.Context(), token)
		if err != nil || claims == nil || !a.acceptsIssuer(claims.RegisteredClaims.Issuer) || !validHumanClaims(claims, time.Now()) {
			w.Header().Set("WWW-Authenticate", challenge+`, error="invalid_token"`)
			http.Error(w, "Invalid auth token", http.StatusUnauthorized)
			return
		}
		custom, ok := claims.CustomClaims.(*customClaims)
		if !ok || !hasScope(custom.Scope, "transport:read") {
			w.Header().Set("WWW-Authenticate", challenge+`, error="insufficient_scope"`)
			http.Error(w, "The transport:read scope is required", http.StatusForbidden)
			return
		}
		id := identity{issuer: claims.RegisteredClaims.Issuer, subject: claims.RegisteredClaims.Subject, scope: custom.Scope}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityContextKey{}, id)))
	})
}

func validHumanClaims(c *validator.ValidatedClaims, now time.Time) bool {
	r := c.RegisteredClaims
	custom, ok := c.CustomClaims.(*customClaims)
	if !ok || r.Issuer == "" || r.Subject == "" || r.Expiry == 0 || now.After(time.Unix(r.Expiry, 0).Add(time.Minute)) {
		return false
	}
	return !strings.HasSuffix(strings.ToLower(r.Subject), "@clients") && custom.GrantType != "client-credentials"
}

func hasScope(scope, required string) bool {
	return slices.Contains(strings.Fields(scope), required)
}

func (a *auth) acceptsIssuer(issuer string) bool {
	return issuer != "" && authissuer.AccountIssuer(issuer) == authissuer.AccountIssuer(a.issuer)
}

func (a *auth) resourceMetadataURL() string {
	return a.resource + "/.well-known/oauth-protected-resource"
}

func (a *auth) metadata(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(struct {
		Resource               string   `json:"resource"`
		AuthorizationServers   []string `json:"authorization_servers"`
		BearerMethodsSupported []string `json:"bearer_methods_supported"`
		ScopesSupported        []string `json:"scopes_supported"`
	}{a.resource, []string{a.issuer}, []string{"header"}, []string{"transport:read", personalRead, personalCreate, personalUpdate, personalDelete}})
}

func userKey(ctx context.Context) string {
	id, ok := ctx.Value(identityContextKey{}).(identity)
	if !ok || id.issuer == "" || id.subject == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(authissuer.AccountIssuer(id.issuer) + "\x00" + id.subject))
	return hex.EncodeToString(sum[:])
}
