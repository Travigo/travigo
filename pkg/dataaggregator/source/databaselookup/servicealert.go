package databaselookup

import (
	"context"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
)

func (s Source) ServiceAlertsForMatchingIdentifiersQuery(q query.ServiceAlertsForMatchingIdentifiers) ([]*ctdf.ServiceAlert, error) {
	collection := database.GetCollection("service_alerts")
	var serviceAlerts []*ctdf.ServiceAlert

	now := time.Now()

	cursor, err := collection.Find(context.Background(), q.ToBson())
	if err != nil {
		return nil, err
	}
	defer cursor.Close(context.Background())
	for cursor.Next(context.Background()) {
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
