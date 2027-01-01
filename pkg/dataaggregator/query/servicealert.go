package query

import (
	"context"

	"go.mongodb.org/mongo-driver/bson"
)

type ServiceAlertsForMatchingIdentifiers struct {
	Context             context.Context
	MatchingIdentifiers []string
}

func (s *ServiceAlertsForMatchingIdentifiers) ToBson() bson.M {
	return bson.M{"matchedidentifiers": bson.M{"$in": s.MatchingIdentifiers}}
}
