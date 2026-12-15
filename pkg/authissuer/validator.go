// Package authissuer validates tokens during Travigo's Auth0 domain transition.
package authissuer

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/jwks"
	"github.com/auth0/go-jwt-middleware/v2/validator"
	"github.com/golang-jwt/jwt/v5"
)

const (
	canonicalDomain = "travigo.uk.auth0.com"
	customDomain    = "auth.travigo.app"
	canonicalIssuer = "https://" + canonicalDomain + "/"
	customIssuer    = "https://" + customDomain + "/"
)

// AllowedDomains returns a configured domain and its explicitly trusted
// same-tenant alias, if any. Other deployments remain single-issuer.
func AllowedDomains(domain string) []string {
	switch domain {
	case canonicalDomain:
		return []string{canonicalDomain, customDomain}
	case customDomain:
		return []string{customDomain, canonicalDomain}
	default:
		return []string{domain}
	}
}

// AccountIssuer keeps the original account namespace. Call only with a
// verified issuer; this does not make an issuer trusted for authentication.
func AccountIssuer(verifiedIssuer string) string {
	if verifiedIssuer == customIssuer {
		return canonicalIssuer
	}
	return verifiedIssuer
}

type validateFunc func(context.Context, string) (any, error)
type keyFunc func(context.Context) (any, error)

// Validator binds each issuer to a separate validator and key provider.
type Validator struct {
	issuer   string
	byIssuer map[string]validateFunc
}

func NewValidator(domain string, audiences []string, customClaims func() validator.CustomClaims) (*Validator, error) {
	return newValidator(domain, audiences, customClaims, func(issuer *url.URL) keyFunc {
		return jwks.NewCachingProvider(issuer, 5*time.Minute).KeyFunc
	})
}

func newValidator(domain string, audiences []string, customClaims func() validator.CustomClaims, provider func(*url.URL) keyFunc) (*Validator, error) {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "/"))
	if domain == "" || strings.ContainsAny(domain, "/:@?#") {
		return nil, errors.New("an Auth0 hostname is required")
	}
	if len(audiences) == 0 {
		return nil, errors.New("an Auth0 audience is required")
	}
	for _, audience := range audiences {
		if strings.TrimSpace(audience) == "" {
			return nil, errors.New("an Auth0 audience is required")
		}
	}

	v := &Validator{issuer: "https://" + domain + "/", byIssuer: make(map[string]validateFunc)}
	for _, allowed := range AllowedDomains(domain) {
		issuer, err := url.Parse("https://" + allowed + "/")
		if err != nil || issuer.Hostname() != allowed || issuer.Path != "/" {
			return nil, errors.New("invalid Auth0 hostname")
		}
		checked, err := validator.New(provider(issuer), validator.RS256, issuer.String(), audiences,
			validator.WithCustomClaims(customClaims), validator.WithAllowedClockSkew(time.Minute))
		if err != nil {
			return nil, fmt.Errorf("configure Auth0 token validator: %w", err)
		}
		v.byIssuer[issuer.String()] = checked.ValidateToken
	}
	return v, nil
}

func (v *Validator) Issuer() string { return v.issuer }

func (v *Validator) ValidateToken(ctx context.Context, token string) (any, error) {
	// The unverified issuer only selects a validator from the fixed map. The
	// original token must then pass that validator's signature, issuer,
	// audience, and time checks. Never derive a key URL from this claim.
	claims := &jwt.RegisteredClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		return nil, errors.New("parse token issuer")
	}
	check, ok := v.byIssuer[claims.Issuer]
	if !ok {
		return nil, errors.New("untrusted token issuer")
	}
	return check(ctx, token)
}
