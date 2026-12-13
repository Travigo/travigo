package developerapi

import (
	"time"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

const (
	accountsCollection = database.DeveloperAccountsCollectionName
	appsCollection     = database.DeveloperAppsCollectionName
	keysCollection     = database.DeveloperAPIKeysCollectionName
	usageCollection    = database.DeveloperUsageCollectionName
	auditCollection    = database.DeveloperAuditCollectionName
)

type accountRecord struct {
	ID            primitive.ObjectID `bson:"_id,omitempty" json:"id"`
	Issuer        string             `bson:"issuer" json:"-"`
	Subject       string             `bson:"subject" json:"-"`
	OwnerKey      string             `bson:"owner_key,omitempty" json:"-"`
	Tier          string             `bson:"tier" json:"tier"`
	Override      *planOverride      `bson:"plan_override,omitempty" json:"-"`
	Status        string             `bson:"status" json:"status"`
	Scopes        []string           `bson:"scopes" json:"-"`
	CreatedAt     time.Time          `bson:"created_at" json:"created_at"`
	UpdatedAt     time.Time          `bson:"updated_at" json:"updated_at"`
	Revision      int64              `bson:"revision" json:"-"`
	QuotaRevision int64              `bson:"quota_revision" json:"-"`
}

type planOverride struct {
	Tier      string    `bson:"tier" json:"tier"`
	ExpiresAt time.Time `bson:"expires_at" json:"expires_at"`
	Actor     string    `bson:"actor" json:"actor"`
	CreatedAt time.Time `bson:"created_at" json:"created_at"`
}

type appRecord struct {
	ID         primitive.ObjectID `bson:"_id,omitempty" json:"-"`
	AccountID  primitive.ObjectID `bson:"account_id" json:"-"`
	Name       string             `bson:"name" json:"name"`
	Scopes     []string           `bson:"scopes" json:"scopes"`
	Status     string             `bson:"status" json:"status"`
	CreatedAt  time.Time          `bson:"created_at" json:"created_at"`
	UpdatedAt  time.Time          `bson:"updated_at" json:"updated_at"`
	DisabledAt *time.Time         `bson:"disabled_at,omitempty" json:"-"`
}

type keyRecord struct {
	ID          primitive.ObjectID `bson:"_id,omitempty" json:"-"`
	PublicID    string             `bson:"public_id" json:"id"`
	AccountID   primitive.ObjectID `bson:"account_id" json:"-"`
	AppID       primitive.ObjectID `bson:"app_id" json:"-"`
	Label       string             `bson:"label" json:"label"`
	Scopes      []string           `bson:"scopes" json:"scopes"`
	Digest      []byte             `bson:"secret_digest" json:"-"`
	DigestVer   int                `bson:"digest_version" json:"-"`
	Status      string             `bson:"status" json:"status"`
	CreatedAt   time.Time          `bson:"created_at" json:"created_at"`
	ExpiresAt   time.Time          `bson:"expires_at" json:"expires_at"`
	RevokedAt   *time.Time         `bson:"revoked_at,omitempty" json:"-"`
	LastUsedAt  *time.Time         `bson:"last_used_at,omitempty" json:"last_used_at"`
	ReplacedBy  string             `bson:"replaced_by,omitempty" json:"-"`
	OverlapEnds *time.Time         `bson:"overlap_ends_at,omitempty" json:"-"`
}

type usageRecord struct {
	AccountID     primitive.ObjectID `bson:"account_id"`
	AppID         primitive.ObjectID `bson:"app_id"`
	KeyID         string             `bson:"key_id"`
	OperationID   string             `bson:"operation_id"`
	Outcome       string             `bson:"outcome"`
	Hour          time.Time          `bson:"hour"`
	Requests      int64              `bson:"requests"`
	Units         int64              `bson:"units"`
	HandlerErrors int64              `bson:"handler_errors"`
	StatusClass   string             `bson:"status_class,omitempty"`
	RecordedAt    time.Time          `bson:"recorded_at"`
	ExpiresAt     time.Time          `bson:"expires_at"`
}

type auditRecord struct {
	AccountID  primitive.ObjectID `bson:"account_id"`
	Actor      string             `bson:"actor"`
	Action     string             `bson:"action"`
	TargetID   string             `bson:"target_id"`
	OccurredAt time.Time          `bson:"occurred_at"`
	Details    bson.M             `bson:"details,omitempty"`
}

type appResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Scopes    []string  `json:"scopes"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type keyResponse struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	Scopes     []string   `json:"scopes"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func appView(app appRecord) appResponse {
	return appResponse{ID: app.ID.Hex(), Name: app.Name, Scopes: app.Scopes, Status: app.Status, CreatedAt: app.CreatedAt, UpdatedAt: app.UpdatedAt}
}

func keyView(key keyRecord) keyResponse {
	status := key.Status
	if status == "active" && !key.ExpiresAt.After(time.Now().UTC()) {
		status = "expired"
	}
	return keyResponse{ID: key.PublicID, Label: key.Label, Scopes: key.Scopes, Status: status, CreatedAt: key.CreatedAt, ExpiresAt: key.ExpiresAt, LastUsedAt: key.LastUsedAt}
}
