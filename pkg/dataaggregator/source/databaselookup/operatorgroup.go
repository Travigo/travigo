package databaselookup

import (
	"context"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
)

func (s Source) OperatorGroupQuery(q query.OperatorGroup) (*ctdf.OperatorGroup, error) {
	collection := database.GetCollection("operator_groups")
	var operator *ctdf.OperatorGroup
	err := collection.FindOne(context.Background(), q.ToBson()).Decode(&operator)

	return operator, err
}
