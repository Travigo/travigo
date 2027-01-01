package routes

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/liip/sheriff"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"gopkg.in/yaml.v3"
)

func marshalSheriffMap(t *testing.T, groups []string, value interface{}) map[string]interface{} {
	t.Helper()
	reduced, err := sheriff.Marshal(&sheriff.Options{Groups: groups}, value)
	if err != nil {
		t.Fatalf("sheriff.Marshal() error = %v", err)
	}
	result, ok := reduced.(map[string]interface{})
	if !ok {
		t.Fatalf("sheriff.Marshal() returned %T, want map", reduced)
	}
	return result
}

func requireKeys(t *testing.T, value map[string]interface{}, expected ...string) {
	t.Helper()
	for _, key := range expected {
		if _, ok := value[key]; !ok {
			t.Errorf("missing key %q in %#v", key, value)
		}
	}
}

func forbidKeys(t *testing.T, value map[string]interface{}, forbidden ...string) {
	t.Helper()
	for _, key := range forbidden {
		if _, ok := value[key]; ok {
			t.Errorf("unexpected key %q in %#v", key, value)
		}
	}
}

func TestWebStopMapSheriffView(t *testing.T) {
	stop := &ctdf.Stop{
		PrimaryIdentifier: "stop-1",
		OtherIdentifiers:  []string{"unused-alias"},
		PrimaryName:       "Central",
		Descriptor:        "Rail station",
		Timezone:          "Europe/London",
		Location:          &ctdf.Location{Type: "Point", Coordinates: []float64{-0.1, 51.5}},
		Services: []*ctdf.Service{{
			PrimaryIdentifier: "service-1", ServiceName: "A", OtherIdentifiers: []string{"unused-service-alias"},
			BrandColour: "112233", TransportType: ctdf.TransportTypeRail, OperatorRef: "unused-operator",
		}},
	}

	result := marshalSheriffMap(t, []string{"web-stop-map"}, stop)
	requireKeys(t, result, "PrimaryIdentifier", "PrimaryName", "Descriptor", "Timezone", "Location", "Services")
	forbidKeys(t, result, "OtherIdentifiers", "DataSource", "PlatformCode", "Active", "TransportTypes")

	services := result["Services"].([]interface{})
	service := services[0].(map[string]interface{})
	requireKeys(t, service, "PrimaryIdentifier", "ServiceName", "BrandColour", "TransportType")
	forbidKeys(t, service, "OtherIdentifiers", "OperatorRef", "Routes", "StopNameOverrides")
}

func TestWebOSMMapSheriffViewDoesNotExposeRawQueryOrElements(t *testing.T) {
	osmStop := &ctdf.OSMStop{
		PrimaryIdentifier: "osm-stop-1",
		Query:             ctdf.OSMStopQuery{OverpassQuery: "large internal query", Endpoint: "internal endpoint"},
		Elements:          []ctdf.OSMElement{{Type: ctdf.OSMElementTypeWay, ID: 99, Tags: map[string]string{"large": "raw"}}},
		Features: []ctdf.OSMStopFeature{{
			Type:        ctdf.OSMStopFeatureTypePlatform,
			Element:     ctdf.OSMElementRef{Type: ctdf.OSMElementTypeWay, ID: 99},
			PrimaryName: "Platform 1", LocalRef: "1", Tags: map[string]string{"name": "duplicate", "large": "unused"},
			Geometry: []ctdf.Location{{Type: "Point", Coordinates: []float64{-0.1, 51.5}}},
		}},
	}

	result := marshalSheriffMap(t, []string{"web-osm-map"}, osmStop)
	requireKeys(t, result, "Features")
	forbidKeys(t, result, "PrimaryIdentifier", "Query", "Elements", "Match", "Station", "StopArea")
	feature := result["Features"].([]interface{})[0].(map[string]interface{})
	requireKeys(t, feature, "Type", "Element", "PrimaryName", "LocalRef", "Geometry")
	forbidKeys(t, feature, "Tags", "Role", "ParkingConfidence", "DistanceMetres")
}

func TestWebRealtimeJourneySheriffViewKeepsOccurrenceIdentityWithoutNestedDomainGraph(t *testing.T) {
	observedAt := time.Now().UTC()
	realtime := &ctdf.RealtimeJourney{
		PrimaryIdentifier:         "realtime-1",
		Journey:                   &ctdf.Journey{PrimaryIdentifier: "nested-journey", Calls: []ctdf.JourneyCall{{StopRef: "nested-stop", Start: true, End: true}}},
		DepartedStop:              &ctdf.Stop{PrimaryIdentifier: "departed"},
		NextStop:                  &ctdf.Stop{PrimaryIdentifier: "next"},
		ActivelyTracked:           true,
		NextStopRef:               "stop-2",
		NextStopIndex:             3,
		VehicleRef:                "15327",
		VehicleRefs:               map[string]string{"sample-feed": "15327"},
		VehicleLocationObservedAt: &observedAt,
		VehicleLocationSource:     "TD",
		VehicleLocationConfidence: "mapped",
		Stops: map[string]*ctdf.RealtimeJourneyStops{
			"stop-2@3": {StopRef: "stop-2", JourneyStopIndex: 3, Stop: &ctdf.Stop{PrimaryIdentifier: "unused-full-stop"}},
		},
		Reliability: ctdf.RealtimeJourneyReliabilityLocationWithTrack,
		DetailedMotorvehicleInformation: ctdf.JourneyDetailedBus{
			RegistrationNumber: "AB24XYZ",
		},
	}

	result := marshalSheriffMap(t, []string{"web-journey-realtime"}, realtime)
	requireKeys(t, result, "ActivelyTracked", "NextStopRef", "NextStopIndex", "Stops", "Reliability")
	forbidKeys(t, result, "PrimaryIdentifier", "Journey", "DepartedStop", "NextStop", "JourneyRunDate", "DataSource")
	requireKeys(t, result, "VehicleLocationObservedAt", "VehicleLocationSource", "VehicleLocationConfidence")
	requireKeys(t, result, "DetailedMotorvehicleInformation")
	forbidKeys(t, result, "DetailedBusInformation", "VehicleRefs")
	if got := result["VehicleRef"]; got != "15327" {
		t.Fatalf("unexpected vehicle reference %v", got)
	}
	journey := marshalSheriffMap(t, []string{"web-journey"}, &ctdf.Journey{RealtimeJourney: realtime})
	if got := journey["RealtimeJourney"].(map[string]interface{})["VehicleRef"]; got != "15327" {
		t.Fatalf("unexpected nested vehicle reference %v", got)
	}
	details := result["DetailedMotorvehicleInformation"].(map[string]interface{})
	if got := details["RegistrationNumber"]; got != "AB24XYZ" {
		t.Fatalf("unexpected vehicle registration %v", got)
	}
	stop := result["Stops"].(map[string]interface{})["stop-2@3"].(map[string]interface{})
	requireKeys(t, stop, "StopRef", "JourneyStopIndex")
	forbidKeys(t, stop, "Stop")
}

func TestWebViewsExposeProviderTimeout(t *testing.T) {
	run := &ctdf.RealtimeJourney{Reliability: ctdf.RealtimeJourneyReliabilityExternalProvided, TimeoutDurationMinutes: 181}
	for _, view := range []string{"web-board", "web-planner", "web-journey", "web-journey-realtime"} {
		result := marshalSheriffMap(t, []string{view}, run)
		requireKeys(t, result, "Reliability", "ModificationDateTime", "TimeoutDurationMinutes")
	}
}

func TestWebBoardSheriffViewKeepsDisplayFieldsWithoutJourneyGraphs(t *testing.T) {
	at := time.Date(2026, 3, 28, 23, 30, 0, 0, time.UTC)
	board := &ctdf.DepartureBoard{
		ServiceDate: ctdf.DateOf(at.Add(time.Hour)),
		Journey: &ctdf.Journey{
			PrimaryIdentifier: "journey-1",
			OtherIdentifiers:  map[string]string{"unused": "alias"},
			Service: &ctdf.Service{
				PrimaryIdentifier: "service-1",
				ServiceName:       "A",
				TransportType:     ctdf.TransportTypeRail,
				Routes:            []ctdf.Route{{Origin: "unused-heavy-route"}},
			},
			Calls: []ctdf.JourneyCall{{StopRef: "unused-heavy-path", Start: true, End: true}},
			RealtimeJourney: &ctdf.RealtimeJourney{
				Reliability: ctdf.RealtimeJourneyReliabilityLocationWithoutTrack,
				Stops:       map[string]*ctdf.RealtimeJourneyStops{"unused": {StopRef: "unused"}},
			},
		},
		DestinationDisplay: "Destination",
		Type:               ctdf.DepartureBoardRecordTypeRealtimeTracked,
		Platform:           "2",
		Time:               at,
	}

	result := marshalSheriffMap(t, []string{"web-board"}, board)
	requireKeys(t, result, "Journey", "DestinationDisplay", "Type", "Platform", "Time", "ServiceDate")
	data, err := json.Marshal(result)
	if err != nil || !strings.Contains(string(data), `"ServiceDate":"2026-03-29"`) || !strings.Contains(string(data), `"Time":"2026-03-28T23:30:00Z"`) {
		t.Fatalf("web board date and time: %s, %v", data, err)
	}
	journey := result["Journey"].(map[string]interface{})
	requireKeys(t, journey, "PrimaryIdentifier", "Service", "RealtimeJourney")
	forbidKeys(t, journey, "OtherIdentifiers", "Path", "Track", "DataSource", "Operator")
	service := journey["Service"].(map[string]interface{})
	requireKeys(t, service, "PrimaryIdentifier", "ServiceName", "TransportType")
	forbidKeys(t, service, "Routes", "OtherIdentifiers", "DataSource")
	realtime := journey["RealtimeJourney"].(map[string]interface{})
	requireKeys(t, realtime, "Reliability", "ModificationDateTime")
	forbidKeys(t, realtime, "Stops", "Journey", "VehicleLocation", "Occupancy")
}

func TestWebPlannerSheriffViewUsesSummaries(t *testing.T) {
	results := &ctdf.JourneyPlanResults{
		OriginStop: ctdf.Stop{PrimaryIdentifier: "origin", PrimaryName: "Origin", OtherIdentifiers: []string{"unused"}},
		JourneyPlans: []ctdf.JourneyPlan{{
			RouteItems: []ctdf.JourneyPlanRouteItem{{
				Type:        ctdf.JourneyPlanRouteItemTypeJourney,
				AmendedPath: true,
				Journey: &ctdf.Journey{
					PrimaryIdentifier: "journey-1",
					Service:           &ctdf.Service{PrimaryIdentifier: "service-1", ServiceName: "A", TransportType: ctdf.TransportTypeRail},
					Calls:             []ctdf.JourneyCall{{StopRef: "unused-heavy-path", Start: true, End: true}},
				},
				OriginStopRef: "origin",
				OriginStop:    &ctdf.Stop{PrimaryIdentifier: "origin", PrimaryName: "Origin"},
			}},
		}},
	}

	result := marshalSheriffMap(t, []string{"web-planner"}, results)
	plans := result["JourneyPlans"].([]interface{})
	item := plans[0].(map[string]interface{})["RouteItems"].([]interface{})[0].(map[string]interface{})
	requireKeys(t, item, "OriginStop", "Journey", "JourneyOriginStopIndex", "JourneyDestinationStopIndex", "ChangeSeconds")
	if item["AmendedPath"] != true {
		t.Fatal("missing amended path for monitoring")
	}
	journey := item["Journey"].(map[string]interface{})
	requireKeys(t, journey, "PrimaryIdentifier", "Service")
	forbidKeys(t, journey, "Path", "Track", "DetailedRailInformation", "DataSource")
}

func TestWebDatasourceProviderAttribution(t *testing.T) {
	const credit = "Based on data from ASHB. [Licence](https://example.org/)"
	var source datasets.DataSource
	if err := yaml.Unmarshal([]byte("provider:\n  attributiontext: >-\n    "+credit), &source); err != nil {
		t.Fatal(err)
	}
	result := marshalSheriffMap(t, []string{"web-datasource"}, source)
	provider := result["Provider"].(map[string]interface{})
	if got := provider["AttributionText"]; got != credit {
		t.Errorf("attribution = %q, want %q", got, credit)
	}
}

func TestWebDatasourceCommercialRestriction(t *testing.T) {
	var dataset datasets.DataSet
	if err := yaml.Unmarshal([]byte("commercialrestricted: true\n"), &dataset); err != nil {
		t.Fatal(err)
	}
	result := marshalSheriffMap(t, []string{"web-datasource"}, dataset)
	if got := result["CommercialRestricted"]; got != true {
		t.Errorf("commercial restriction = %v, want true", got)
	}
}

func TestWebDatasourceSheriffViewExcludesAuthenticationConfiguration(t *testing.T) {
	source := datasets.DataSource{
		Identifier:           "provider",
		SourceAuthentication: &datasets.SourceAuthentication{AuthHeader: "SECRET_ENV_NAME"},
		Datasets: []datasets.DataSet{{
			Identifier: "schedule", Source: "https://example.com", CustomConfig: map[string]string{"unused": "value"},
		}},
	}
	result := marshalSheriffMap(t, []string{"web-datasource"}, source)
	requireKeys(t, result, "Identifier", "Datasets")
	forbidKeys(t, result, "SourceAuthentication")
	dataset := result["Datasets"].([]interface{})[0].(map[string]interface{})
	requireKeys(t, dataset, "Identifier", "Source", "SupportedObjects")
	forbidKeys(t, dataset, "CustomConfig", "RefreshInterval", "IgnoreObjects", "LinkedDataset")
}

func TestWebSavedSheriffViewEmbedsOnlyTheHydratedSummary(t *testing.T) {
	saved := &ctdf.SavedObject{
		PrimaryIdentifier: "saved-1",
		UserID:            "private-user-id",
		Type:              "Stop",
		ObjectIdentifier:  "stop-1",
		Object: &ctdf.Stop{
			PrimaryIdentifier: "stop-1",
			PrimaryName:       "Central",
			OtherIdentifiers:  []string{"unused-alias"},
			Services: []*ctdf.Service{{
				PrimaryIdentifier: "service-1",
				ServiceName:       "A",
				OtherIdentifiers:  []string{"unused-service-alias"},
			}},
		},
	}

	result := marshalSheriffMap(t, []string{"web-saved"}, saved)
	requireKeys(t, result, "PrimaryIdentifier", "Type", "ObjectIdentifier", "Object")
	forbidKeys(t, result, "UserID")
	stop := result["Object"].(map[string]interface{})
	requireKeys(t, stop, "PrimaryIdentifier", "PrimaryName", "Services")
	forbidKeys(t, stop, "OtherIdentifiers", "DataSource", "Location")
	service := stop["Services"].([]interface{})[0].(map[string]interface{})
	requireKeys(t, service, "PrimaryIdentifier", "ServiceName")
	forbidKeys(t, service, "OtherIdentifiers", "Routes", "StopNameOverrides")
}

func TestWebNotificationSubscriptionSheriffViewEmbedsResolvedReferences(t *testing.T) {
	subscription := &ctdf.UserNotificationSubscription{
		PrimaryIdentifier: "subscription-1",
		UserID:            "private-user-id",
		EventType:         ctdf.EventTypeRealtimeJourneyPlatformChanged,
		Values: ctdf.UserNotificationSubscriptionValues{
			JourneyRef: "journey-1",
			StopRefs:   []string{"stop-1"},
		},
		Subject: &ctdf.Journey{
			PrimaryIdentifier:  "journey-1",
			DestinationDisplay: "Destination",
			Calls:              []ctdf.JourneyCall{{StopRef: "unused-heavy-path", Start: true, End: true}},
		},
		PlatformStops: []*ctdf.Stop{{
			PrimaryIdentifier: "stop-1",
			PrimaryName:       "Platform stop",
			OtherIdentifiers:  []string{"unused-alias"},
		}},
	}

	result := marshalSheriffMap(t, []string{"web-notification-subscription", "web-notification"}, subscription)
	requireKeys(t, result, "id", "eventType", "values", "subject", "platformStops")
	forbidKeys(t, result, "UserID", "Program")
	subject := result["subject"].(map[string]interface{})
	requireKeys(t, subject, "PrimaryIdentifier", "DestinationDisplay")
	forbidKeys(t, subject, "Path", "DataSource", "RealtimeJourney")
	platformStop := result["platformStops"].([]interface{})[0].(map[string]interface{})
	requireKeys(t, platformStop, "PrimaryIdentifier", "PrimaryName")
	forbidKeys(t, platformStop, "OtherIdentifiers", "Location", "Services")
}

func TestLegacyDatasourceJSONDoesNotExposeAuthenticationConfiguration(t *testing.T) {
	source := datasets.DataSource{
		Identifier:           "provider",
		SourceAuthentication: &datasets.SourceAuthentication{AuthHeader: "SECRET_ENV_NAME"},
	}
	payload, err := json.Marshal(source)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var result map[string]interface{}
	if err := json.Unmarshal(payload, &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	forbidKeys(t, result, "SourceAuthentication")
}

func TestWebViewsAreSmallerThanLegacyJourneyAndOSMPayloads(t *testing.T) {
	largeText := make([]byte, 32*1024)
	journey := &ctdf.Journey{
		PrimaryIdentifier: "journey-1",
		Service:           &ctdf.Service{PrimaryIdentifier: "service-1", ServiceName: "A"},
		RealtimeJourney: &ctdf.RealtimeJourney{
			Journey: &ctdf.Journey{PrimaryIdentifier: "duplicated-journey", Calls: []ctdf.JourneyCall{{StopRef: "origin", Stop: &ctdf.Stop{PrimaryName: string(largeText)}, Start: true, End: true}}},
		},
	}
	osmStop := &ctdf.OSMStop{
		Query:    ctdf.OSMStopQuery{OverpassQuery: string(largeText)},
		Elements: []ctdf.OSMElement{{Tags: map[string]string{"raw": string(largeText)}}},
		Features: []ctdf.OSMStopFeature{{Type: ctdf.OSMStopFeatureTypeStation}},
	}

	assertSmaller := func(name string, value interface{}, legacyGroups, webGroups []string) {
		t.Helper()
		legacy, _ := sheriff.Marshal(&sheriff.Options{Groups: legacyGroups}, value)
		web, _ := sheriff.Marshal(&sheriff.Options{Groups: webGroups}, value)
		legacyJSON, _ := json.Marshal(legacy)
		webJSON, _ := json.Marshal(web)
		if len(webJSON) >= len(legacyJSON) {
			t.Errorf("%s web payload = %d bytes, legacy = %d bytes", name, len(webJSON), len(legacyJSON))
		}
	}

	assertSmaller("journey", journey, []string{"basic", "detailed"}, []string{"web-journey"})
	assertSmaller("osm", osmStop, []string{"basic", "detailed", "internal"}, []string{"web-osm-map"})
}

func TestMarshalWithSheriffViewRejectsArbitraryGroups(t *testing.T) {
	app := fiber.New()
	app.Get("/", func(c *fiber.Ctx) error {
		_, err := marshalWithSheriffView(c, struct {
			Internal string `groups:"internal"`
		}{Internal: "secret"}, []string{"basic"}, sheriffViews{"web": {"web-stop-summary"}})
		if err != nil {
			return sheriffViewError(c, err)
		}
		return c.SendStatus(fiber.StatusOK)
	})

	response, err := app.Test(httptest.NewRequest("GET", "/?view=internal", nil), int(time.Second.Milliseconds()))
	if err != nil {
		t.Fatalf("app.Test() error = %v", err)
	}
	if response.StatusCode != fiber.StatusBadRequest {
		t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusBadRequest)
	}
}

func TestPassingPathIsStoredButExcludedFromJourneyViews(t *testing.T) {
	journey := ctdf.Journey{Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
		OriginStopRef: "a", DestinationStopRef: "b", PassingPath: []string{"gb-tiploc-hidden"},
	})}
	data, err := bson.Marshal(journey)
	if err != nil {
		t.Fatal(err)
	}
	var stored ctdf.Journey
	if err := bson.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if got := stored.Calls[0].Outgoing.PassingPath; len(got) != 1 || got[0] != "gb-tiploc-hidden" {
		t.Fatalf("stored passing path = %v", got)
	}
	for _, view := range []string{"detailed", "web-journey", "departureboard-cache"} {
		result, err := marshalLegacyJourney(&sheriff.Options{Groups: []string{view}}, &journey)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := result.(map[string]any)["Path"]; !ok {
			t.Fatalf("%s: passenger path missing", view)
		}
		jsonData, err := json.Marshal(result)
		if err != nil || strings.Contains(string(jsonData), "gb-tiploc-hidden") {
			t.Fatalf("%s: journey JSON = %s, %v", view, jsonData, err)
		}
	}
	jsonData, err := json.Marshal(journey)
	if err != nil || strings.Contains(string(jsonData), "gb-tiploc-hidden") {
		t.Fatalf("plain journey JSON = %s, %v", jsonData, err)
	}
}

func TestJourneyPathTrackDefaultsMatchSheriffCompatibility(t *testing.T) {
	arrival := ctdf.ServiceTimeAt(9, 0, 0)
	journey := &ctdf.Journey{
		PrimaryIdentifier: "journey-1",
		Calls: []ctdf.JourneyCall{
			{StopRef: "origin", Departure: arrival.Add(-time.Minute), Platform: "1", Activity: []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup}, Start: true},
			{StopRef: "middle", Arrival: arrival, Departure: arrival.Add(10 * time.Minute), Platform: "2", Activity: []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivitySetdown, ctdf.JourneyPathItemActivityPickup}},
			{StopRef: "destination", Arrival: arrival.Add(20 * time.Minute), Platform: "3", Activity: []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivitySetdown}, End: true},
		},
	}

	groups := []string{"basic", "detailed"}
	legacy, err := marshalLegacyJourney(&sheriff.Options{Groups: groups}, journey)
	if err != nil {
		t.Fatal(err)
	}
	legacyJourney := legacy.(map[string]interface{})
	path := legacyJourney["Path"].([]interface{})
	leg := path[0].(map[string]interface{})
	track, ok := leg["Track"].([]interface{})
	if !ok || len(track) != 0 {
		t.Fatalf("legacy sheriff track = %#v, want empty array", leg["Track"])
	}
	if _, ok := leg["OriginActivity"].([]interface{}); !ok {
		t.Fatalf("legacy sheriff origin activity = %#v, want array", leg["OriginActivity"])
	}
	if _, ok := leg["DestinationActivity"].([]interface{}); !ok {
		t.Fatalf("legacy sheriff destination activity = %#v, want array", leg["DestinationActivity"])
	}
	if got, ok := leg["DestinationArrivalTime"].(ctdf.ServiceTime); !ok || !got.Equal(arrival) {
		t.Fatalf("legacy sheriff destination arrival = %#v, want %s", leg["DestinationArrivalTime"], arrival)
	}
	if got := leg["DestinationPlatform"]; got != "2" {
		t.Fatalf("legacy destination platform = %#v, want canonical platform 2", got)
	}
	secondLeg := path[1].(map[string]interface{})
	if got := secondLeg["OriginPlatform"]; got != "2" {
		t.Fatalf("legacy next origin platform = %#v, want canonical platform 2", got)
	}
	if got, ok := secondLeg["OriginArrivalTime"].(ctdf.ServiceTime); !ok || !got.Equal(arrival) {
		t.Fatalf("legacy next origin arrival = %#v, want canonical arrival %s", secondLeg["OriginArrivalTime"], arrival)
	}
	for _, side := range []struct {
		leg   map[string]interface{}
		field string
	}{{leg, "DestinationActivity"}, {secondLeg, "OriginActivity"}} {
		activity, err := json.Marshal(side.leg[side.field])
		if err != nil || string(activity) != `["Setdown","Pickup"]` {
			t.Errorf("legacy %s = %s, want canonical middle-call activity", side.field, activity)
		}
	}

	internal, err := marshalLegacyJourney(&sheriff.Options{Groups: []string{"basic", "detailed", "internal"}}, journey)
	if err != nil {
		t.Fatal(err)
	}
	internalPath := internal.(map[string]interface{})["Path"].([]interface{})
	if got := internalPath[0].(map[string]interface{})["TrackRef"]; got != "" {
		t.Fatalf("legacy internal track ref = %#v, want empty string", got)
	}

	plainJSON, err := json.Marshal(legacyRealtimeJSON(&ctdf.RealtimeJourney{Journey: journey}))
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Journey map[string]any
	}
	if err := json.Unmarshal(plainJSON, &response); err != nil {
		t.Fatal(err)
	}
	legacyJSONJourney := response.Journey
	forbidKeys(t, legacyJSONJourney, "Calls")
	legacyJSONPath := legacyJSONJourney["Path"].([]interface{})
	legacyJSONLeg := legacyJSONPath[0].(map[string]interface{})
	if track, exists := legacyJSONLeg["Track"]; !exists || track != nil {
		t.Fatalf("plain JSON legacy track = %#v, want null", track)
	}
	if got, ok := legacyJSONLeg["DestinationArrivalTime"].(string); !ok || got != "0000-01-01T09:00:00Z" {
		t.Fatalf("plain JSON destination arrival = %#v, want %s", legacyJSONLeg["DestinationArrivalTime"], "0000-01-01T09:00:00Z")
	}
	if trackRef, exists := legacyJSONLeg["TrackRef"]; !exists || trackRef != "" {
		t.Fatalf("plain JSON legacy track ref = %#v, want empty string", trackRef)
	}
}

func TestJourneyCallsFormatUsesCanonicalCallFields(t *testing.T) {
	arrival := ctdf.ServiceTimeAt(9, 0, 0)
	journey := &ctdf.Journey{Calls: []ctdf.JourneyCall{{
		StopRef: "stop", Arrival: arrival, Departure: arrival.Add(time.Minute), Platform: "2",
		Activity: []ctdf.JourneyPathItemActivity{ctdf.JourneyPathItemActivityPickup}, Start: true,
	}}}
	app := fiber.New()
	app.Get("/", func(c *fiber.Ctx) error {
		result, err := marshalJourneyView(c, journey, []string{"basic", "detailed"}, nil)
		if err != nil {
			return sheriffViewError(c, err)
		}
		return c.JSON(result)
	})
	response, err := app.Test(httptest.NewRequest("GET", "/?path_format=calls", nil), int(time.Second.Milliseconds()))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
	}
	var result map[string]interface{}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	calls, ok := result["Calls"].([]interface{})
	if !ok || len(calls) != 1 {
		t.Fatalf("Calls = %#v, want one call", result["Calls"])
	}
	call := calls[0].(map[string]interface{})
	requireKeys(t, call, "Arrival", "Departure", "Platform", "Activity")
	forbidKeys(t, call, "IncomingArrival", "IncomingPlatform", "OriginActivity", "DestinationActivity")
	forbidKeys(t, result, "Path")
}

func TestFareResponseOmitsPartialTotalsAndRetainsEligibleLeg(t *testing.T) {
	price := &ctdf.FareMoney{AmountMinor: 500, Exponent: 2, Currency: "GBP"}
	options := []ctdf.FareQuoteAlternative{{Eligibility: "eligible", Price: *price, Tickets: []ctdf.FareTicketCoverage{{OfferRef: "offer", FromLeg: 1, ToLeg: 1}}}}
	q := &ctdf.FareQuote{Certainty: ctdf.FareCertaintyPartial, Price: price, Alternatives: options, Components: []ctdf.FareQuoteComponent{
		{Certainty: ctdf.FareCertaintyComputed, Price: price, Alternatives: options},
		{Certainty: ctdf.FareCertaintyPartial, Price: price, Alternatives: options},
	}}
	plans := &ctdf.JourneyPlanResults{JourneyPlans: []ctdf.JourneyPlan{{Fare: q}}}
	preparePlannerFares(plans)
	for _, view := range []string{"basic", "web-planner"} {
		result := marshalSheriffMap(t, []string{view}, q)
		encoded, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var decoded ctdf.FareQuote
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Price != nil || len(decoded.Alternatives) > 0 || len(decoded.Components) != 2 || decoded.Components[0].Price == nil || decoded.Components[1].Price != nil || len(decoded.Components[1].Alternatives) > 0 || !strings.Contains(string(encoded), `"offer_ref":"offer"`) || !strings.Contains(string(encoded), `"eligibility":"eligible"`) {
			t.Fatalf("%s: %s", view, encoded)
		}
	}
}

func TestStopSearchIncludesPlannerTimezone(t *testing.T) {
	stop := &ctdf.Stop{PrimaryIdentifier: "PAR", Timezone: "Europe/Paris"}
	if got := marshalSheriffMap(t, []string{"web-stop-search"}, stop)["Timezone"]; got != stop.Timezone {
		t.Fatalf("timezone %v", got)
	}
}

func TestPlannerReturnCoverageViews(t *testing.T) {
	ticket := ctdf.FareTicketCoverage{FromLeg: 2, ToLeg: 2, ReturnFromLeg: 1, ReturnToLeg: 1, ProductType: ctdf.FareProductTypeReturn}
	q := &ctdf.FareQuote{Alternatives: []ctdf.FareQuoteAlternative{{Tickets: []ctdf.FareTicketCoverage{ticket}}}}
	r := &ctdf.JourneyPlanResults{ReturnJourneyPlans: []ctdf.JourneyPlan{{}}, RoundTrips: []ctdf.RoundTrip{{Fare: q}}}
	for _, view := range []string{"basic", "web-planner"} {
		data, err := json.Marshal(marshalSheriffMap(t, []string{view}, r))
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{`"ReturnJourneyPlans"`, `"RoundTrips"`, `"OutwardIndex":0`, `"ReturnIndex":0`, `"return_from_leg":1`, `"from_leg":2`} {
			if !strings.Contains(string(data), key) {
				t.Fatalf("%s omitted %s: %s", view, key, data)
			}
		}
	}
}

func TestStopAccessibilityDetailView(t *testing.T) {
	zero, nextDay := 0, 1
	stop := &ctdf.Stop{Accessibility: &ctdf.AccessibilityProfile{
		WheelchairAccess: "no", NumberOfSteps: &zero, AssistanceAvailable: "partial",
		AssistanceAvailabilityCondition: "Available at certain times",
		AssistanceOperatorRef:           "DEMO", AssistanceBookingPhoneNumber: "01632960000",
		AssistanceTimes: []ctdf.AssistanceDay{{
			Days:      []string{"Saturday"},
			Timebands: []ctdf.AssistanceTimeband{{StartTime: "21:00:00", EndTime: "01:00:00", DayOffset: &nextDay}},
		}},
		Note: "Meet at bay 2.", InformationURL: "https://example.org/access",
	}}
	summary := marshalSheriffMap(t, []string{"web-stop-summary"}, stop)["Accessibility"].(map[string]interface{})
	requireKeys(t, summary, "WheelchairAccess", "AssistanceAvailable")
	forbidKeys(t, summary, "AssistanceTimes", "AssistanceBookingPhoneNumber", "AssistanceOperatorRef", "Note", "InformationURL")
	detail := marshalSheriffMap(t, []string{"web-stop-detail"}, stop)
	data, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	var result ctdf.Stop
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	p := result.Accessibility
	if p == nil || p.WheelchairAccess != "no" || p.StepFreeAccess != "" || p.NumberOfSteps == nil || *p.NumberOfSteps != 0 ||
		p.AssistanceOperatorRef != "DEMO" || p.AssistanceBookingPhoneNumber != "01632960000" ||
		p.AssistanceAvailabilityCondition != "Available at certain times" || p.Note != "Meet at bay 2." || p.InformationURL != "https://example.org/access" ||
		len(p.AssistanceTimes) != 1 || len(p.AssistanceTimes[0].Days) != 1 || p.AssistanceTimes[0].Days[0] != "Saturday" || len(p.AssistanceTimes[0].Timebands) != 1 {
		t.Fatalf("unexpected stop accessibility: %s", data)
	}
	hours := p.AssistanceTimes[0].Timebands[0]
	if hours.StartTime != "21:00:00" || hours.EndTime != "01:00:00" || hours.DayOffset == nil || *hours.DayOffset != 1 {
		t.Fatalf("lost overnight assistance times: %s", data)
	}
}
