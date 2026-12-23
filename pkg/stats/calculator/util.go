package calculator

import (
	"context"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

func CountAggregate(collection *mongo.Collection, aggregateKey string) (map[string]int, error) {
	countMap := map[string]int{}

	aggregation := mongo.Pipeline{
		bson.D{
			{Key: "$group",
				Value: bson.D{
					{Key: "_id", Value: aggregateKey},
					{Key: "count", Value: bson.D{{Key: "$sum", Value: 1}}},
				},
			},
		},
	}
	var result []struct {
		ID    *string `bson:"_id"`
		Count int
	}
	cursor, err := collection.Aggregate(context.Background(), aggregation)
	if err != nil {
		return nil, err
	}
	if err := cursor.All(context.Background(), &result); err != nil {
		return nil, err
	}

	for _, record := range result {
		id := "Unknown"
		if record.ID != nil {
			id = *record.ID
		}
		countMap[id] = record.Count
	}
	return countMap, nil
}

func CountCountries(datasources map[string]int) map[string]int {
	countries := map[string]int{}

	for datasource, count := range datasources {
		// Making a big assumption here
		datasourceSplit := strings.Split(datasource, "-")
		country := datasourceSplit[0]

		if country == "travigo" {
			continue
		}

		countries[country] += count
	}

	return countries
}
