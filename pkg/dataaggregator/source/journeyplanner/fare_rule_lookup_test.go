package journeyplanner

import (
	"context"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
)

func TestFareRuleEndpointRefsPreservesTransfersAndGroups(t *testing.T) {
	first := &ctdf.Journey{Calls: []ctdf.JourneyCall{
		{StopRef: "start", Outgoing: &ctdf.JourneyLeg{OriginFareLocationRef: "stage-start"}},
		{StopRef: "intermediate", Outgoing: &ctdf.JourneyLeg{DestinationFareLocationRef: "stage-transfer"}},
		{StopRef: "transfer"},
	}}
	second := &ctdf.Journey{Calls: []ctdf.JourneyCall{
		{StopRef: "transfer", Outgoing: &ctdf.JourneyLeg{OriginFareLocationRef: "stage-transfer", DestinationFareLocationRef: "stage-end"}},
		{StopRef: "end"},
	}}
	items := []ctdf.JourneyPlanRouteItem{
		{Journey: first, JourneyOriginStopIndex: 0, JourneyDestinationStopIndex: 2, OriginStopRef: "start", DestinationStopRef: "transfer"},
		{Journey: second, JourneyOriginStopIndex: 0, JourneyDestinationStopIndex: 1, OriginStopRef: "transfer", DestinationStopRef: "end"},
	}
	locations := map[string]ctdf.FareLocation{
		"stage-start": {ParentRef: "start-group"}, "start-group": {},
		"stage-transfer": {ParentRef: "transfer-group"}, "transfer-group": {},
		"stage-end": {ParentRef: "end-group"}, "end-group": {},
		"intermediate-group": {StopRefs: []string{"intermediate"}},
		"start-stop-group":   {StopRefs: []string{"start"}},
	}
	origins, destinations := fareRuleEndpointRefs(items, locations)
	for _, ref := range []string{"start", "stage-start", "start-group", "start-stop-group", "transfer", "stage-transfer", "transfer-group"} {
		if !origins[ref] {
			t.Errorf("missing origin %q: %v", ref, origins)
		}
	}
	for _, ref := range []string{"transfer", "stage-transfer", "transfer-group", "end", "stage-end", "end-group"} {
		if !destinations[ref] {
			t.Errorf("missing destination %q: %v", ref, destinations)
		}
	}
	if origins["intermediate-group"] || destinations["intermediate-group"] || origins["end-group"] || destinations["start-group"] {
		t.Fatalf("intermediate or wrong-side group included: origins=%v destinations=%v", origins, destinations)
	}
	// Cross-item origin/destination combinations must remain available for joined
	// legs and rules whose scope is the entire journey.
	if !origins["start-group"] || !destinations["end-group"] {
		t.Fatal("lost whole-journey endpoints")
	}
}

func TestResolveFareVersionHeadRejectsAmbiguousLinks(t *testing.T) {
	linked := []ctdf.FareVersionHead{
		{DatasetID: "fare-a", ActiveVersionID: "v1", LinkedScheduleDatasetID: "schedule*"},
		{DatasetID: "fare-b", ActiveVersionID: "v2", LinkedScheduleDatasetID: "sched*"},
	}
	if _, err := resolveLinkedFareHead("schedule", linked); err == nil {
		t.Fatal("expected overlapping linked heads to be reported as ambiguous")
	}
}

func TestFareEvaluationMetadataLookupsUseCatalogueBatchOnly(t *testing.T) {
	catalogue := &fareCatalogue{
		stopCodes:       map[string]fareStopCodes{"stop": parseFareStopCodes([]string{"GB-CRS-ABC", "GB-NLC-1234"})},
		services:        map[string]ctdf.Service{},
		serviceNetworks: map[string][]string{"service": {"network"}},
	}
	// No database connection is configured in package tests. These evaluator
	// lookups must remain fully satisfied from the catalogue snapshot.
	if networks := catalogue.serviceNetworks["service"]; len(networks) != 1 || networks[0] != "network" {
		t.Fatalf("unexpected service networks: %v", networks)
	}
	call := &ctdf.JourneyCall{StopRef: "stop"}
	if matches, known := fareJourneyCallMatchesCRS(catalogue, call, "abc"); !matches || !known {
		t.Fatalf("CRS lookup = (%v, %v), want (true, true)", matches, known)
	}
	if matches, known := fareJourneyCallMatchesNLC(catalogue, call, "1234"); !matches || !known {
		t.Fatalf("NLC lookup = (%v, %v), want (true, true)", matches, known)
	}
	if matches, known := fareJourneyCallMatchesNLC(catalogue, &ctdf.JourneyCall{StopRef: "missing"}, "1234"); matches || known {
		t.Fatalf("missing-stop NLC lookup = (%v, %v), want (false, false)", matches, known)
	}
}

func TestFareEndpointRefsIncludesParentOfMatchingStageNumber(t *testing.T) {
	refs := map[string]bool{}
	locations := map[string]ctdf.FareLocation{
		"catalogue-stage": {FareRecord: ctdf.FareRecord{SourceIdentifier: "123"}, Type: ctdf.FareLocationTypeStage, ParentRef: "stage-parent"},
		"stage-parent":    {},
	}
	addFareEndpointRefs(refs, "stop", "schedule-fare-location-stage-123", locations)
	if !refs["stage-parent"] {
		t.Fatalf("stage parent missing: %v", refs)
	}
}

func TestFareHeadResolutionSharesActiveVersions(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("direct and linked heads", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		shared := bson.D{{Key: "datasetid", Value: "owner"}, {Key: "activeversionid", Value: "v1"}, {Key: "linkedscheduledatasetid", Value: "schedule-*"}}
		direct := bson.D{{Key: "datasetid", Value: "schedule-direct"}, {Key: "activeversionid", Value: "v2"}}
		ns := mt.DB.Name() + ".fare_versions"
		mt.AddMockResponses(mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, shared, direct), mtest.CreateCursorResponse(0, ns, mtest.FirstBatch, shared))
		heads, failures := activeFareVersionHeads(context.Background(), []string{"owner", "schedule-a", "schedule-b", "schedule-direct", "absent"})
		if len(failures) != 0 || heads["owner"] == nil || heads["schedule-a"] != heads["owner"] || heads["schedule-b"] != heads["owner"] || heads["schedule-direct"] == nil || heads["schedule-direct"].ActiveVersionID != "v2" || heads["absent"] != nil {
			mt.Fatalf("unexpected resolved heads %v, errors %v", heads, failures)
		}
		if got := len(mt.GetAllStartedEvents()); got != 2 {
			mt.Fatalf("resolved five schedules with %d database commands, want two", got)
		}
	})
}

func TestFareStopCodesRespectHydratedCalls(t *testing.T) {
	catalogue := &fareCatalogue{stopCodes: map[string]fareStopCodes{"s": parseFareStopCodes([]string{"GB-CRS-OLD", "GB-NLC-1111"})}}
	call := &ctdf.JourneyCall{StopRef: "s", Stop: &ctdf.Stop{OtherIdentifiers: []string{"provider:NEW", "GB-NLC-2222"}}}
	if ok, known := fareJourneyCallMatchesCRS(catalogue, call, "new"); !ok || !known {
		t.Fatalf("hydrated CRS match = %t, known = %t", ok, known)
	}
	if ok, known := fareJourneyCallMatchesNLC(catalogue, call, "1111"); ok || !known {
		t.Fatalf("stale NLC match = %t, known = %t", ok, known)
	}
}
