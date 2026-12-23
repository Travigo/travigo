package ctdf

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

const OperatorNOCFormat = "gb-noc-%s"
const OperatorNOCIDFormat = "gb-nocid-%s"
const OperatorTOCFormat = "gb-toc-%s"

type Operator struct {
	PrimaryIdentifier string   `groups:"basic,departures-llm,web-operator-list,web-operator-detail,web-operator-group,web-planner,web-notification" bson:",omitempty"`
	OtherIdentifiers  []string `groups:"detailed" bson:",omitempty"`

	CreationDateTime     time.Time `groups:"detailed" bson:",omitempty"`
	ModificationDateTime time.Time `groups:"detailed" bson:",omitempty"`

	DataSource *DataSourceReference `groups:"detailed,web-operator-detail" bson:",omitempty"`

	PrimaryName string   `groups:"basic,departures-llm,web-operator-list,web-operator-detail,web-operator-group,web-planner,web-notification" bson:",omitempty"`
	OtherNames  []string `groups:"detailed,web-operator-detail" bson:",omitempty"`

	OperatorGroupRef string         `groups:"internal" bson:",omitempty"`
	OperatorGroup    *OperatorGroup `groups:"detailed,web-operator-detail" bson:"-"`

	TransportType TransportType `groups:"detailed" bson:",omitempty"`

	Licence string `groups:"internal" bson:",omitempty"`

	Website     string            `groups:"detailed,web-operator-detail" bson:",omitempty"`
	Email       string            `groups:"detailed,web-operator-detail" bson:",omitempty"`
	Address     string            `groups:"detailed" bson:",omitempty"`
	PhoneNumber string            `groups:"detailed,web-operator-detail" bson:",omitempty"`
	SocialMedia map[string]string `groups:"detailed,web-operator-detail" bson:",omitempty"`

	Regions []string `groups:"detailed" bson:",omitempty"`
}

func (operator *Operator) GetReferences() error {
	return operator.GetOperatorGroup()
}
func (operator *Operator) GetOperatorGroup() error {
	if operator.OperatorGroupRef == "" {
		return nil
	}
	operatorGroupsCollection := database.GetCollection("operator_groups")
	err := operatorGroupsCollection.FindOne(context.Background(), bson.M{"identifier": operator.OperatorGroupRef}).Decode(&operator.OperatorGroup)
	if err == mongo.ErrNoDocuments {
		return nil
	}
	return err
}

func (operator *Operator) UniqueHash() string {
	hash := sha256.New()

	hash.Write([]byte(fmt.Sprintf("%s %s %s %s %s %s %s %s %s %s %s %s %s",
		operator.PrimaryIdentifier,
		operator.OtherIdentifiers,
		operator.PrimaryName,
		operator.OtherNames,
		operator.OperatorGroupRef,
		operator.TransportType,
		operator.Licence,
		operator.Website,
		operator.Email,
		operator.Address,
		operator.PhoneNumber,
		operator.SocialMedia,
		operator.Regions,
	)))

	return fmt.Sprintf("%x", hash.Sum(nil))
}
