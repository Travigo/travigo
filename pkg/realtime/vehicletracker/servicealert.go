package vehicletracker

import (
	"errors"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

func (consumer *BatchConsumer) updateServiceAlert(matchedIdentifiers []string, vehicleUpdateEvent *VehicleUpdateEvent) (mongo.WriteModel, error) {
	sx := vehicleUpdateEvent.SourceType == "siri-sx"
	until := vehicleUpdateEvent.ServiceAlertUpdate.ValidUntil
	if len(matchedIdentifiers) == 0 && !(sx && !until.IsZero() && !until.After(time.Now())) {
		return nil, errors.New("No matching identifiers")
	}

	serviceAlert := ctdf.ServiceAlert{
		PrimaryIdentifier:    vehicleUpdateEvent.LocalID,
		OtherIdentifiers:     map[string]string{},
		CreationDateTime:     time.Time{},
		ModificationDateTime: vehicleUpdateEvent.RecordedAt,
		DataSource:           vehicleUpdateEvent.DataSource,
		AlertType:            vehicleUpdateEvent.ServiceAlertUpdate.Type,
		Title:                vehicleUpdateEvent.ServiceAlertUpdate.Title,
		Text:                 vehicleUpdateEvent.ServiceAlertUpdate.Description,
		MatchedIdentifiers:   matchedIdentifiers,
		ValidFrom:            vehicleUpdateEvent.ServiceAlertUpdate.ValidFrom,
		ValidUntil:           vehicleUpdateEvent.ServiceAlertUpdate.ValidUntil,
	}
	serviceAlert.StripHTML()

	updateModel := mongo.NewUpdateOneModel()
	updateModel.SetFilter(bson.M{"primaryidentifier": vehicleUpdateEvent.LocalID})
	if sx && !vehicleUpdateEvent.RecordedAt.IsZero() {
		// Match by identity even for stale revisions. A timestamp filter on an
		// upsert would insert another document when the newer one exists.
		updateModel.SetUpdate(mongo.Pipeline{{{Key: "$replaceWith", Value: bson.M{"$cond": bson.A{
			bson.M{"$gt": bson.A{"$modificationdatetime", vehicleUpdateEvent.RecordedAt}},
			"$$ROOT", bson.M{"$mergeObjects": bson.A{"$$ROOT", bson.M{"$literal": serviceAlert}}},
		}}}}})
	} else {
		updateModel.SetUpdate(bson.M{"$set": serviceAlert})
	}
	updateModel.SetUpsert(true)

	return updateModel, nil
}
