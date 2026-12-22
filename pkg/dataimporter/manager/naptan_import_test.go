package manager

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

// The manager must not clean up stops_raw/stop_groups, update the source hash,
// or record a success report after any of NaPTAN's three write phases fails.
func TestNaPTANFailedWriteNeverFinalisesSnapshot(t *testing.T) {
	const head = `<NaPTAN CreationDateTime="2026-12-22T00:00:00" ModificationDateTime="2026-12-22T00:00:00" SchemaVersion="2.5"><StopAreas><StopArea><StopAreaCode>test-area</StopAreaCode><StopAreaType>GRLS</StopAreaType></StopArea></StopAreas><StopPoints>`
	const point = `<StopPoint><AtcoCode>ID</AtcoCode><Descriptor><CommonName>Test</CommonName></Descriptor><Place><Location><Translation><Longitude>-0.1</Longitude><Latitude>51.5</Latitude></Translation></Location></Place><StopClassification><StopType>KIND</StopType></StopClassification></StopPoint>`
	ordinary := strings.NewReplacer("ID", "ordinary", "KIND", "BCT").Replace(point)
	rail := strings.NewReplacer("ID", "rail", "KIND", "RLY").Replace(point)
	metro := strings.NewReplacer("ID", "metro", "KIND", "MET").Replace(point)
	ferry := strings.NewReplacer("ID", "ferry", "KIND", "FER").Replace(point)
	doc := head + ordinary + rail + metro + ferry + "</StopPoints></NaPTAN>"
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for i, phase := range []string{"stop groups", "ordinary stops", "station stops"} {
		mt.Run(phase, func(mt *mtest.T) {
			previous := database.Instance
			database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
			mt.Cleanup(func() { database.Instance = previous })
			file := filepath.Join(mt.TempDir(), "naptan.xml")
			if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
				mt.Fatal(err)
			}
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch, bson.D{{Key: "dataset", Value: "gb-dft-naptan"}, {Key: "hash", Value: "prior-hash"}}))
			for j := 0; j < i; j++ {
				mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}))
			}
			// A non-retryable command error models a failed Mongo write without
			// depending on a real replica set, networking or driver retry timing.
			mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 2, Message: "simulated station import write failure"}))
			// If a broken importer proceeds to cleanup or a later phase, let
			// those commands succeed; command monitoring below catches them.
			for range 10 {
				mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}))
			}
			err := ImportDataset(&datasets.DataSet{
				Identifier: "gb-dft-naptan", Format: datasets.DataSetFormatNaPTAN, Source: file,
				SupportedObjects: datasets.SupportedObjects{Stops: true, StopGroups: true},
			}, true, false)
			if err == nil || !strings.Contains(err.Error(), phase) {
				mt.Fatalf("expected %s error, got %v", phase, err)
			}
			events := mt.GetAllStartedEvents()
			if len(events) != i+2 {
				mt.Fatalf("expected only version read and %d attempted writes, got %v", i+1, events)
			}
			for _, ev := range events[1:] {
				if ev.CommandName != "update" {
					mt.Fatalf("unexpected finalisation command %s", ev.CommandName)
				}
				coll := ev.Command.Lookup("update").StringValue()
				if coll != "stop_groups" && coll != "stops_raw" {
					mt.Fatalf("unexpected write to %s", coll)
				}
			}
		})
	}

	mt.Run("truncated XML", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		file := filepath.Join(mt.TempDir(), "truncated.xml")
		f, err := os.Create(file)
		if err != nil {
			mt.Fatal(err)
		}
		if _, err = io.WriteString(f, head+ordinary); err != nil {
			mt.Fatal(err)
		}
		if err = f.Close(); err != nil {
			mt.Fatal(err)
		}
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch, bson.D{{Key: "dataset", Value: "gb-dft-naptan"}, {Key: "hash", Value: "prior-hash"}}))
		err = ImportDataset(&datasets.DataSet{Identifier: "gb-dft-naptan", Format: datasets.DataSetFormatNaPTAN, Source: file, SupportedObjects: datasets.SupportedObjects{Stops: true, StopGroups: true}}, true, false)
		if err == nil {
			mt.Fatal("truncated snapshot accepted")
		}
		events := mt.GetAllStartedEvents()
		if len(events) != 1 || events[0].CommandName != "find" {
			mt.Fatalf("expected only version lookup; got %v", events)
		}
	})
}
