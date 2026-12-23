package calculator

import (
	"context"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

type StopsStats struct {
	Total int

	Datasets  map[string]int
	Providers map[string]int
	Countries map[string]int
}

func GetStops() (StopsStats, error) {
	stats := StopsStats{}
	stopsCollection := database.GetCollection("stops")
	numberStops, err := stopsCollection.CountDocuments(context.Background(), bson.D{})
	if err != nil {
		return stats, err
	}
	stats.Total = int(numberStops)

	stats.Datasets, err = CountAggregate(stopsCollection, "$datasource.datasetid")
	if err != nil {
		return stats, err
	}
	stats.Providers, err = CountAggregate(stopsCollection, "$datasource.providerid")
	if err != nil {
		return stats, err
	}
	stats.Countries = CountCountries(stats.Datasets)

	return stats, nil
}
