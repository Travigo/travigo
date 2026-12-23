package railutils

import (
	"context"
	"fmt"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func CancellationAlertID(date, journey string) string {
	return fmt.Sprintf("gb-railcancel-%s:%s", date, journey)
}

func CreateServiceAlert(serviceAlert ctdf.ServiceAlert) {
	serviceAlert.StripHTML()
	serviceAlertCollection := database.GetCollection("service_alerts")

	filter := bson.M{"primaryidentifier": serviceAlert.PrimaryIdentifier}
	update := bson.M{"$set": serviceAlert}
	opts := options.Update().SetUpsert(true)
	if _, err := serviceAlertCollection.UpdateOne(context.Background(), filter, update, opts); err != nil {
		log.Error().Err(err).Str("alert", serviceAlert.PrimaryIdentifier).Msg("Failed to save rail alert")
	}
}

func DeleteServiceAlert(id string) error {
	serviceAlertCollection := database.GetCollection("service_alerts")
	filter := bson.M{"primaryidentifier": id}

	_, err := serviceAlertCollection.DeleteOne(context.Background(), filter)
	if err != nil {
		log.Error().Err(err).Str("alert", id).Msg("Failed to delete rail alert")
	}
	return err
}
