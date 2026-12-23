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

func TestRejectTruncatedFeed(t *testing.T) {
	ds := datasets.DataSet{}
	ds.SupportedObjects.ServiceAlerts = true
	for _, doc := range []string{"<Siri><data>", "<Siri><PtSituationElement>"} {
		importer := SiriSX{reader: strings.NewReader(doc)}
		if _, err := importer.Import(ds, &ctdf.DataSourceReference{}); err == nil {
			t.Fatal("accepted truncated XML")
		}
	}
}

func TestSituationIdentityAndValidity(t *testing.T) {
	queue := rmq.NewTestQueue("alerts")
	item := SituationElement{ParticipantRef: "agency", Summary: "Diversion", Consequence: []Consequence{{AffectedStopPoints: []AffectedStopPoint{{StopPointRef: "a"}, {StopPointRef: "b"}}}}}
	submit := func() string {
		ok, err := SubmitToProcessQueue(queue, &item, datasets.DataSet{Identifier: "feed"}, &ctdf.DataSourceReference{})
		if err != nil || !ok {
			t.Fatalf("submission: %v %v", ok, err)
		}
		event, err := vehicletracker.DecodeRealtimeQueueEvent([]byte(queue.LastDeliveries[len(queue.LastDeliveries)-1]))
		if err != nil {
			t.Fatal(err)
		}
		if event.ServiceAlertUpdate.ValidUntil.After(time.Now()) == (item.Progress == "closed") {
			t.Fatal("wrong validity")
		}
		return event.LocalID
	}
	id := submit()
	stops := item.Consequence[0].AffectedStopPoints
	stops[0], stops[1] = stops[1], stops[0]
	if submit() != id {
		t.Fatal("target order changed identity")
	}
	stops[0].StopPointRef = "c"
	if submit() == id {
		t.Fatal("different targets collided")
	}
	item.SituationNumber = "1"
	id = submit()
	item.Summary = "Revised"
	if submit() != id {
		t.Fatal("revision changed identity")
	}
	item.Progress = "closed"
	if submit() != id {
		t.Fatal("withdrawal changed identity")
	}
	item.Progress = ""
	item.SituationNumber = "2"
	if submit() == id {
		t.Fatal("distinct provider IDs collided")
	}
	for _, end := range []string{"2020-01-01T00:00:00Z", "bad"} {
		item.ValidityPeriod.EndTime = end
		ok, err := SubmitToProcessQueue(queue, &item, datasets.DataSet{}, &ctdf.DataSourceReference{})
		if ok || (err != nil) != (end == "bad") {
			t.Fatalf("end=%s ok=%t err=%v", end, ok, err)
		}
	}
}
