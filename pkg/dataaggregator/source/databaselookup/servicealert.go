package databaselookup

import (
	"cmp"
	"context"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
)

func (s Source) ServiceAlertsForMatchingIdentifiersQuery(q query.ServiceAlertsForMatchingIdentifiers) ([]*ctdf.ServiceAlert, error) {
	collection := database.GetCollection("service_alerts")
	var serviceAlerts []*ctdf.ServiceAlert

	ctx := cmp.Or(q.Context, context.Background())
	now := time.Now()

	cursor, err := collection.Find(ctx, q.ToBson())
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var serviceAlert ctdf.ServiceAlert
		err := cursor.Decode(&serviceAlert)
		if err != nil {
			return nil, err
		}

		if serviceAlert.IsValid(now) {
			serviceAlerts = append(serviceAlerts, &serviceAlert)
		}
	}

	if err := cursor.Err(); err != nil {
		return nil, err
	}
	return serviceAlerts, nil
}
