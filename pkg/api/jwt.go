package api

import (
	"context"
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/jwks"
	"github.com/auth0/go-jwt-middleware/v2/validator"
	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/developerapi"
)

// CustomClaims contains custom data we want from the token.
type CustomClaims struct {
	Scope       string   `json:"scope"`
	Permissions []string `json:"permissions"`
	GrantType   string   `json:"gty"`
	ClientID    string   `json:"azp"`
}

// Validate does nothing for this example, but we need
// it to satisfy validator.CustomClaims interface.
func (c CustomClaims) Validate(ctx context.Context) error {
	return nil
}

// A non-nil client ID requires a verified WebUI user, including for staff routes.
// Only the legacy account routes support loopback single-user mode.
func loginMiddleware(validate func(context.Context, string) (any, error), localUser string, portalClient *string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		token := developerapi.Bearer(c)
		if token == "" || strings.HasPrefix(token, "trv_live_") {
			return c.Status(401).JSON(fiber.Map{"error": "A valid bearer token is required"})
		}
		if localUser != "" && portalClient == nil {
			c.Locals("account_userid", localUser)
			c.Locals("account_permissions", []string{"admin:all"})
			return c.Next()
		}
		value, err := validate(c.UserContext(), token)
		if err != nil {
			return c.Status(401).JSON(fiber.Map{"error": "Invalid auth token"})
		}
		claims := value.(*validator.ValidatedClaims)
		custom := claims.CustomClaims.(*CustomClaims)
		user := claims.RegisteredClaims.Subject
		if portalClient != nil && (*portalClient == "" || custom.ClientID != *portalClient || user == "" || claims.RegisteredClaims.Issuer == "" || strings.HasSuffix(user, "@clients") || custom.GrantType == "client-credentials") {
			return c.Status(401).JSON(fiber.Map{"error": "A WebUI human user token is required"})
		}
		c.Locals("account_issuer", claims.RegisteredClaims.Issuer)
		c.Locals("account_userid", user)
		c.Locals("account_permissions", custom.Permissions)
		return c.Next()
	}
}

func newJWTValidator() *validator.Validator {
	issuerURL, err := url.Parse("https://" + os.Getenv("AUTH0_DOMAIN") + "/")
	if err != nil {
		log.Fatalf("Failed to parse the issuer url: %v", err)
	}

	provider := jwks.NewCachingProvider(issuerURL, 5*time.Minute)

	jwtValidator, err := validator.New(
		provider.KeyFunc,
		validator.RS256,
		issuerURL.String(),
		[]string{os.Getenv("AUTH0_AUDIENCE")},
		validator.WithCustomClaims(
			func() validator.CustomClaims {
				return &CustomClaims{}
			},
		),
		validator.WithAllowedClockSkew(time.Minute),
	)
	if err != nil {
		log.Fatalf("Failed to set up the jwt validator")
	}
	return jwtValidator
}
