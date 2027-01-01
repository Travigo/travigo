package databaselookup

import (
	"cmp"
	"context"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
)

func (s Source) OperatorQuery(operatorQuery query.Operator) (*ctdf.Operator, error) {
	collection := database.GetCollection("operators")
	var operator *ctdf.Operator
	err := collection.FindOne(cmp.Or(operatorQuery.Context, context.Background()), operatorQuery.ToBson()).Decode(&operator)

	return operator, err
}
