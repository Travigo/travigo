package siri_lite

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
)

func TestSIRILitePublishesBinaryActualAndPrediction(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	actual := now.Add(-2 * time.Minute)
	prediction := now.Add(3 * time.Minute)
	doc := fmt.Sprintf(`{
	  "ResponseTimestamp":%q,
	  "EstimatedVehicleJourney":[{
	    "LineRef":"route",
	    "FramedVehicleJourneyRef":{"DataFrameRef":%q,"DatedVehicleJourneyRef":"trip"},
	    "RecordedCall":[{"StopPointRef":"first","Order":1,"ActualArrivalTime":%q,"RecordedAtTime":%q,"VersionRef":"revision"}],
	    "EstimatedCall":[{"StopPointRef":"next","Order":2,"ExpectedArrivalTime":%q}]
	  }]
	}`, now.Format(time.RFC3339), now.Format("2006-01-02"), actual.Format(time.RFC3339), now.Format(time.RFC3339), prediction.Format(time.RFC3339))
	dataset := datasets.DataSet{Identifier: "lite", LinkedDataset: "schedule"}
	dataset.SupportedObjects.RealtimeJourneys = true
	queue := rmq.NewTestQueue("realtime-queue")
	importer := SiriLite{}
	importer.SetupRealtimeQueue(queue)
	if err := importer.ParseFile(strings.NewReader(doc)); err != nil {
		t.Fatal(err)
	}
	if _, err := importer.Import(dataset, &ctdf.DataSourceReference{DatasetID: dataset.Identifier}); err != nil {
		t.Fatal(err)
	}
	if len(queue.LastDeliveries) != 1 {
		t.Fatalf("submitted %d updates, expected one", len(queue.LastDeliveries))
	}
	event, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(queue.LastDeliveries[0]))
	if err != nil {
		t.Fatal(err)
	}
	update := event.VehicleLocationUpdate
	if event.SourceType != "siri-lite" || event.SubmittedAt.IsZero() || update == nil || update.Timeframe != now.Format("2006-01-02") {
		t.Fatalf("lost SIRI Lite queue metadata: %+v", event)
	}
	if len(update.ActualStopUpdates) != 1 || !update.ActualStopUpdates[0].ArrivalTime.Equal(actual) ||
		update.ActualStopUpdates[0].StopID != "schedule-stop-first" || update.ActualStopUpdates[0].SourceRevision != "revision" ||
		!update.ActualStopUpdates[0].RevisionAt.Equal(now) || !update.ActualStopUpdates[0].HasOrder || update.ActualStopUpdates[0].Order != 0 {
		t.Fatalf("lost actual evidence, revision or explicit order: %+v", update.ActualStopUpdates)
	}
	if len(update.StopUpdates) != 1 || update.StopUpdates[0].StopID != "schedule-stop-next" || !update.StopUpdates[0].ArrivalTime.Equal(prediction) {
		t.Fatalf("actual and prediction became conflated: %+v", update.StopUpdates)
	}
}
