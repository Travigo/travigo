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
	"github.com/travigo/travigo/pkg/util"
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

// EnsureValidToken is a middleware that will check the validity of our JWT.
func EnsureValidToken() fiber.Handler {
	jwtValidator := newJWTValidator()
	return func(c *fiber.Ctx) (err error) {
		authorizationHeaders := c.Context().Request.Header.PeekAll("Authorization")
		if len(authorizationHeaders) != 1 {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "A single bearer token is required"})
		}
		parts := strings.Fields(string(authorizationHeaders[0]))
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || len(parts[1]) > 8192 {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "A valid bearer token is required"})
		}
		claimsI, jwtErr := jwtValidator.ValidateToken(context.Background(), parts[1])
		env := util.GetEnvironmentVariables()
		if jwtErr == nil || env["TRAVIGO_SINGLE_USER_MODE"] != "" {
			var userID string
			var permissions []string
			if env["TRAVIGO_SINGLE_USER_MODE"] != "" {
				userID = env["TRAVIGO_SINGLE_USER_MODE"]
				permissions = []string{"admin:all"}
			} else {
				claims := claimsI.(*validator.ValidatedClaims)
				customClaims := claims.CustomClaims.(*CustomClaims)
				userID = claims.RegisteredClaims.Subject
				allowedClientID := strings.TrimSpace(os.Getenv("AUTH0_ALLOWED_CLIENT_ID"))
				if userID == "" || strings.HasSuffix(userID, "@clients") || customClaims.ClientID == "" || customClaims.ClientID != allowedClientID || customClaims.GrantType == "client-credentials" {
					return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "A WebUI human user token is required"})
				}
				permissions = customClaims.Permissions
				c.Locals("account_issuer", claims.RegisteredClaims.Issuer)
				c.Locals("account_grant_type", customClaims.GrantType)
				c.Locals("account_client_id", customClaims.ClientID)
			}
			c.Locals("account_userid", userID)
			c.Locals("account_permissions", permissions)
			return c.Next()
		}
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Invalid auth token"})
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
