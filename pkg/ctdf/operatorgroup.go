package ctdf

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

const OperatorGroupIDFormat = "gb-nocgroup-%s"

type OperatorGroup struct {
	Identifier string `groups:"basic,web-operator-detail,web-operator-group"`
	Name       string `groups:"basic,web-operator-detail,web-operator-group"`

	DataSource *DataSourceReference `groups:"internal"`

	Operators []*Operator `bson:"-" groups:"detailed,web-operator-group"`

	CreationDateTime     time.Time `groups:"detailed"`
	ModificationDateTime time.Time `groups:"detailed"`
}

func (group *OperatorGroup) GetReferences() error {
	return group.GetOperators()
}
func (group *OperatorGroup) GetOperators() error {
	return group.GetOperatorsContext(context.Background())
}

func (group *OperatorGroup) GetOperatorsContext(ctx context.Context) error {
	operatorsCollection := database.GetCollection("operators")
	cursor, err := operatorsCollection.Find(ctx, bson.M{"operatorgroupref": group.Identifier})

	if err != nil {
		return err
	}
	return cursor.All(ctx, &group.Operators)
}

func (group *OperatorGroup) UniqueHash() string {
	hash := sha256.New()

	hash.Write([]byte(fmt.Sprintf("%s %s",
		group.Identifier,
		group.Name,
	)))

	return fmt.Sprintf("%x", hash.Sum(nil))
}
