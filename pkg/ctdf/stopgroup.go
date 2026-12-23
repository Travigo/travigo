package ctdf

import (
	"context"
	"time"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

const StopGroupIDFormat = "gb-stopgroup-%s"

type StopGroup struct {
	PrimaryIdentifier string   `groups:"basic"`
	OtherIdentifiers  []string `groups:"basic"`

	CreationDateTime     time.Time `groups:"detailed"`
	ModificationDateTime time.Time `groups:"detailed"`

	DataSource *DataSourceReference `groups:"internal"`

	Name   string `groups:"basic"`
	Type   string `groups:"basic"`
	Status string `groups:"basic"`

	Stops []Stop `bson:"-" groups:"detailed"`
}

func (stopGroup *StopGroup) GetStops() error {
	stopsCollection := database.GetCollection("stops")
	cursor, err := stopsCollection.Find(context.Background(), bson.M{"associations.associatedidentifier": stopGroup.PrimaryIdentifier})

	if err != nil {
		return err
	}
	return cursor.All(context.Background(), &stopGroup.Stops)
}
