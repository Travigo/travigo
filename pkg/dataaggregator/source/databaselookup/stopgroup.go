package databaselookup

import (
	"context"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
)

func (s Source) StopGroupQuery(stopQuery query.StopGroup) (*ctdf.StopGroup, error) {
	collection := database.GetCollection("stop_groups")
	var stopGroup *ctdf.StopGroup
	err := collection.FindOne(context.Background(), stopQuery.ToBson()).Decode(&stopGroup)

	return stopGroup, err
}
