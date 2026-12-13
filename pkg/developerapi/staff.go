package developerapi

import (
	"errors"
	"slices"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

const maxPlanOverrideDuration = 30 * 24 * time.Hour

type updatePlanRequest struct {
	Tier              string     `json:"tier"`
	OverrideTier      string     `json:"override_tier,omitempty"`
	OverrideExpiresAt *time.Time `json:"override_expires_at,omitempty"`
}

func updateAccountPlan(c *fiber.Ctx) error {
	if !hasDeveloperManagementPermission(c) {
		return problem(c, fiber.StatusForbidden, "developer_management_forbidden", "Developer management permission is required")
	}
	accountID, err := primitive.ObjectIDFromHex(c.Params("accountID"))
	if err != nil {
		return notFound(c)
	}
	var request updatePlanRequest
	if err := decodeBody(c, &request); err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_request", "The plan update is invalid")
	}
	if _, ok := tiers[request.Tier]; !ok {
		return problem(c, fiber.StatusBadRequest, "invalid_tier", "The plan tier is not supported")
	}
	now := time.Now().UTC()
	var override *planOverride
	if request.OverrideTier != "" || request.OverrideExpiresAt != nil {
		if _, ok := tiers[request.OverrideTier]; !ok || request.OverrideExpiresAt == nil || !request.OverrideExpiresAt.After(now) || request.OverrideExpiresAt.After(now.Add(maxPlanOverrideDuration)) {
			return problem(c, fiber.StatusBadRequest, "invalid_override", "A plan override must use a supported tier and expire within 30 days")
		}
		actor, _ := c.Locals("account_userid").(string)
		expiresAt := request.OverrideExpiresAt.UTC()
		override = &planOverride{Tier: request.OverrideTier, ExpiresAt: expiresAt, Actor: actor, CreatedAt: now}
	}
	actor, _ := c.Locals("account_userid").(string)
	details := bson.M{"tier": request.Tier}
	if override != nil {
		details["override_tier"] = override.Tier
		details["override_expires_at"] = override.ExpiresAt
	}
	err = withAccountTransaction(c.UserContext(), accountID, func(ctx mongo.SessionContext, _ accountRecord) error {
		set := bson.M{"tier": request.Tier, "updated_at": now}
		update := bson.M{"$set": set, "$inc": bson.M{"quota_revision": 1}}
		if override != nil {
			set["plan_override"] = override
		} else {
			update["$unset"] = bson.M{"plan_override": ""}
		}
		if _, err := database.GetCollection(accountsCollection).UpdateOne(ctx, bson.M{"_id": accountID, "status": "active"}, update); err != nil {
			return err
		}
		_, err := database.GetCollection(auditCollection).InsertOne(ctx, auditRecord{
			AccountID: accountID, Actor: actor, Action: "plan.updated", TargetID: accountID.Hex(), OccurredAt: now, Details: details,
		})
		return err
	})
	if errors.Is(err, mongo.ErrNoDocuments) {
		return notFound(c)
	}
	if err != nil {
		return httpError(c, err, "Plan update")
	}
	var account accountRecord
	if err := database.GetCollection(accountsCollection).FindOne(c.UserContext(), bson.M{"_id": accountID}).Decode(&account); err != nil {
		return httpError(c, err, "Plan lookup")
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(accountView(account))
}

func hasDeveloperManagementPermission(c *fiber.Ctx) bool {
	permissions, _ := c.Locals("account_permissions").([]string)
	return slices.Contains(permissions, "developer:manage") || slices.Contains(permissions, "admin:all")
}
