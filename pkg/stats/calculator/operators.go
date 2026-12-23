package calculator

import (
	"context"

	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
)

type OperatorsStats struct {
	Total int

	Datasets  map[string]int
	Providers map[string]int
	Countries map[string]int
}

func GetOperators() (OperatorsStats, error) {
	stats := OperatorsStats{}
	operatorsCollection := database.GetCollection("operators")
	numberoperators, err := operatorsCollection.CountDocuments(context.Background(), bson.D{})
	if err != nil {
		return stats, err
	}
	stats.Total = int(numberoperators)

	stats.Datasets, err = CountAggregate(operatorsCollection, "$datasource.datasetid")
	if err != nil {
		return stats, err
	}
	stats.Providers, err = CountAggregate(operatorsCollection, "$datasource.providerid")
	if err != nil {
		return stats, err
	}
	stats.Countries = CountCountries(stats.Datasets)

	return stats, nil
}
