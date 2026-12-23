package calculator

import (
	"context"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

type ServiceAlertsStats struct {
	Total    int
	Active   int
	Inactive int

	Datasets   map[string]int
	Providers  map[string]int
	Countries  map[string]int
	AlertTypes map[string]int
}

func GetServiceAlerts() (ServiceAlertsStats, error) {
	numberActiveAlerts := 0
	numberInactiveAlerts := 0
	collection := database.GetCollection("service_alerts")

	now := time.Now()

	cursor, err := collection.Find(context.Background(), bson.M{})
	if err != nil {
		return ServiceAlertsStats{}, err
	}
	defer cursor.Close(context.Background())
	for cursor.Next(context.Background()) {
		var serviceAlert ctdf.ServiceAlert
		err := cursor.Decode(&serviceAlert)
		if err != nil {
			return ServiceAlertsStats{}, err
		}

		if serviceAlert.IsValid(now) {
			numberActiveAlerts += 1
		} else {
			numberInactiveAlerts += 1
		}
	}

	if err := cursor.Err(); err != nil {
		return ServiceAlertsStats{}, err
	}
	datasources, err := CountAggregate(collection, "$datasource.datasetid")
	if err != nil {
		return ServiceAlertsStats{}, err
	}
	providers, err := CountAggregate(collection, "$datasource.providerid")
	if err != nil {
		return ServiceAlertsStats{}, err
	}
	alertTypes, err := CountAggregate(collection, "$alerttype")
	if err != nil {
		return ServiceAlertsStats{}, err
	}

	return ServiceAlertsStats{
		Total:    numberActiveAlerts + numberInactiveAlerts,
		Active:   numberActiveAlerts,
		Inactive: numberInactiveAlerts,

		Datasets:   datasources,
		Providers:  providers,
		Countries:  CountCountries(datasources),
		AlertTypes: alertTypes,
	}, nil
}
