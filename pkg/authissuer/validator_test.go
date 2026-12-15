package authissuer

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/validator"
	"github.com/golang-jwt/jwt/v5"
)

type fixtureClaims struct {
	Scope string `json:"scope"`
}

func (*fixtureClaims) Validate(context.Context) error { return nil }

func TestTravigoDomainTransitionValidatesEachIssuer(t *testing.T) {
	keys := map[string]*rsa.PrivateKey{}
	for _, domain := range []string{canonicalDomain, customDomain} {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		keys[domain] = key
	}
	const audience = "https://api.travigo.app"
	v, err := newValidator(customDomain, []string{audience}, func() validator.CustomClaims { return &fixtureClaims{} },
		func(u *url.URL) keyFunc {
			return func(context.Context) (any, error) { return &keys[u.Hostname()].PublicKey, nil }
		})
	if err != nil {
		t.Fatal(err)
	}
	if got := v.Issuer(); got != customIssuer {
		t.Fatalf("advertised issuer = %q", got)
	}
	for _, tc := range []struct {
		name, issuer, audience, key string
		exp                         time.Duration
		valid                       bool
	}{
		{"canonical", canonicalIssuer, audience, canonicalDomain, time.Hour, true},
		{"custom", customIssuer, audience, customDomain, time.Hour, true},
		{"other hostname", "https://another.example/", audience, customDomain, time.Hour, false},
		{"wrong signing key", customIssuer, audience, canonicalDomain, time.Hour, false},
		{"wrong audience", customIssuer, "https://mcp.travigo.app", customDomain, time.Hour, false},
		{"expired", customIssuer, audience, customDomain, -time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"iss": tc.issuer, "sub": "auth0|the-same-account", "aud": tc.audience,
				"iat": now.Add(-2 * time.Hour).Unix(), "exp": now.Add(tc.exp).Unix(), "scope": "transport:read",
			}).SignedString(keys[tc.key])
			if err != nil {
				t.Fatal(err)
			}
			value, err := v.ValidateToken(t.Context(), token)
			if !tc.valid {
				if err == nil {
					t.Fatal("unexpectedly accepted token")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			claims := value.(*validator.ValidatedClaims)
			if claims.RegisteredClaims.Issuer != tc.issuer || claims.RegisteredClaims.Subject != "auth0|the-same-account" ||
				claims.CustomClaims.(*fixtureClaims).Scope != "transport:read" || AccountIssuer(claims.RegisteredClaims.Issuer) != canonicalIssuer {
				t.Fatalf("incorrect verified account claims: %+v", claims.RegisteredClaims)
			}
		})
	}
}

func TestOtherDeploymentsStaySingleIssuer(t *testing.T) {
	const another = "other.auth0.com"
	if got := AllowedDomains(another); !reflect.DeepEqual(got, []string{another}) {
		t.Fatalf("unexpected trust for custom deployment: %v", got)
	}
	lookup := func(issuer *url.URL) keyFunc { t.Errorf("unexpected provider lookup: %s", issuer); return nil }
	if _, err := newValidator("auth.travigo.app/path", []string{"x"}, nil, lookup); err == nil {
		t.Fatal("accepted a path as part of the hostname")
	}
	if _, err := newValidator(customDomain, []string{""}, nil, lookup); err == nil {
		t.Fatal("accepted an empty audience")
	}
}
