package calculator

import (
	"context"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

type ServicesStats struct {
	Total int

	TransportTypes map[string]int
	Datasets       map[string]int
	Providers      map[string]int
	Countries      map[string]int
}

func GetServices() (ServicesStats, error) {
	stats := ServicesStats{
		TransportTypes: map[string]int{},
		Datasets:       map[string]int{},
	}
	servicesCollection := database.GetCollection("services")

	numberServices, err := servicesCollection.CountDocuments(context.Background(), bson.D{})
	if err != nil {
		return stats, err
	}
	stats.Total = int(numberServices)

	stats.TransportTypes, err = CountAggregate(servicesCollection, "$transporttype")
	if err != nil {
		return stats, err
	}
	stats.Datasets, err = CountAggregate(servicesCollection, "$datasource.datasetid")
	if err != nil {
		return stats, err
	}
	stats.Providers, err = CountAggregate(servicesCollection, "$datasource.providerid")
	if err != nil {
		return stats, err
	}
	stats.Countries = CountCountries(stats.Datasets)

	return stats, nil
}
