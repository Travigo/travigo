package databaselookup

import (
	"cmp"
	"context"
	"errors"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
)

func (s Source) ServiceQuery(q query.Service) (*ctdf.Service, error) {
	collection := database.GetCollection("services")
	var service *ctdf.Service
	collection.FindOne(cmp.Or(q.Context, context.Background()), q.ToBson()).Decode(&service)

	if service == nil {
		return nil, errors.New("could not find a matching Service")
	} else {
		return service, nil
	}
}
