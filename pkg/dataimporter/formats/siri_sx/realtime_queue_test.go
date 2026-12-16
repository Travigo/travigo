package siri_sx

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/realtime/vehicletracker"
)

type failedSiriSXQueue struct {
	rmq.Queue
	err error
}

func (q failedSiriSXQueue) PublishBytes(...[]byte) error { return q.err }

func TestSIRISXPublishesBinaryAlertOrReturnsQueueError(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	doc := fmt.Sprintf(`<Siri><PtSituationElement><VersionedAtTime>%s</VersionedAtTime>
	<ValidityPeriod><StartTime>%s</StartTime><EndTime>%s</EndTime></ValidityPeriod>
	<Summary>Service disruption</Summary><Description>Road closed</Description>
	<Consequences><Consequence><Severity>severe</Severity><Affects><StopPoints><AffectedStopPoint>
	<StopPointRef>stop</StopPointRef></AffectedStopPoint></StopPoints></Affects></Consequence></Consequences></PtSituationElement></Siri>`,
		now.Format(time.RFC3339), now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	dataset := datasets.DataSet{Identifier: "sx"}
	dataset.SupportedObjects.ServiceAlerts = true
	run := func(queue rmq.Queue) error {
		importer := SiriSX{}
		importer.SetupRealtimeQueue(queue)
		if err := importer.ParseFile(strings.NewReader(doc)); err != nil {
			return err
		}
		_, err := importer.Import(dataset, &ctdf.DataSourceReference{DatasetID: dataset.Identifier})
		return err
	}
	queue := rmq.NewTestQueue("realtime-queue")
	if err := run(queue); err != nil {
		t.Fatal(err)
	}
	if len(queue.LastDeliveries) != 1 {
		t.Fatalf("submitted %d alerts, expected one", len(queue.LastDeliveries))
	}
	event, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(queue.LastDeliveries[0]))
	if err != nil {
		t.Fatal(err)
	}
	alert := event.ServiceAlertUpdate
	if alert == nil || event.SourceType != "siri-sx" || event.MessageType != vehicletracker.VehicleUpdateEventTypeServiceAlert ||
		event.SubmittedAt.IsZero() || !event.RecordedAt.Equal(now) || alert.Type != ctdf.ServiceAlertTypeWarning ||
		alert.Title != "Service disruption" || len(alert.IdentifyingInformation) != 1 || alert.IdentifyingInformation[0]["StopPointRef"] != "stop" {
		t.Fatalf("wrong binary alert or lack of metadata: %+v", event)
	}
	sentinel := errors.New("queue unavailable")
	if err := run(failedSiriSXQueue{err: sentinel}); !errors.Is(err, sentinel) {
		t.Fatalf("reported SIRI-SX publish failure as success: %v", err)
	}
}
