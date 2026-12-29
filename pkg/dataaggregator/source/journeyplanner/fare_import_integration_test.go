package journeyplanner

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/formats/netex"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func fareTestDatabase(t *testing.T) (context.Context, *mongo.Database) {
	t.Helper()
	uri := os.Getenv("TRAVIGO_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set TRAVIGO_TEST_MONGODB_URI to run fare integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Disconnect(context.Background()) })
	db := client.Database(fmt.Sprintf("travigo_fare_quote_test_%d", time.Now().UnixNano()))
	t.Cleanup(func() { db.Drop(context.Background()) })
	previous := database.Instance
	database.Instance = &database.MongoInstance{Client: client, Database: db}
	t.Cleanup(func() { database.Instance = previous })
	return ctx, db
}

func TestFareFallbackMatchesOnlyRelevantExplicitReferences(t *testing.T) {
	ctx, db := fareTestDatabase(t)
	plan, _ := pricingTrip("A", "B")
	_, err := db.Collection("services").InsertOne(ctx, bson.M{"primaryidentifier": "service", "networkref": "network"})
	if err != nil {
		t.Fatal(err)
	}
	var rules []any
	for _, refs := range [][3]string{{"", "", ""}, {"A", "elsewhere", "other"}, {"other", "B", "other"}, {"elsewhere", "other", "network"}, {"A", "other", "other"}} {
		rules = append(rules, bson.M{"datasetid": "fares", "fareversionid": "v", "emptyfieldsarefallback": true, "originref": refs[0], "destinationref": refs[1], "networkref": refs[2]})
	}
	if _, err := db.Collection("fare_leg_rules").InsertMany(ctx, rules); err != nil {
		t.Fatal(err)
	}
	c := loadFareCatalogueForHead(ctx, &ctdf.FareVersionHead{DatasetID: "fares", ActiveVersionID: "v"}, plan.RouteItems, "", "", nil, nil)
	for ref, got := range map[string]map[string]bool{"A": c.explicitFareOrigins, "B": c.explicitFareDestinations, "network": c.explicitFareNetworks} {
		if len(got) != 1 || !got[ref] {
			t.Fatalf("expected only %s, got %v (%s)", ref, got, c.reason)
		}
	}
}

// Keep the importer, version lookup and planner in the same test. It is
// possible for all three to work in isolation but disagree on a reference.
func TestFareNestedBODSImportToQuote(t *testing.T) {
	ctx, db := fareTestDatabase(t)
	feed := netex.Fares{SourceNamespace: "bods-feed-7", SourceOperators: []string{"TEST"}}
	input := `<FareFrame><FrameDefaults><DefaultCurrency>GBP</DefaultCurrency></FrameDefaults>
 <UserProfile id="adult"><Name>Adult</Name><UserType>adult</UserType></UserProfile>
 <UserProfile id="child"><Name>Child</Name><UserType>child</UserType></UserProfile>
 <PreassignedFareProduct id="s"><Name>Single</Name><ProductType>singleTrip</ProductType></PreassignedFareProduct>
 <FareTable id="fares"><PreassignedFareProductRef ref="s"/>
 <includes>
 <FareTable id="unscoped"><FarePrice id="wildcard"><Amount>0</Amount></FarePrice></FareTable>
 <FareTable id="line"><LineRef ref="service"/>
 <cells>
 <Cell><UserProfileRef ref="adult"/><FarePrice id="adult-price"><Amount>4.00</Amount></FarePrice></Cell>
 <Cell>
  <FarePrice id="child-price"><UserProfileRef ref="child"/><Amount>2.00</Amount></FarePrice>
  <FarePrice id="evening-price"><TimebandRef ref="evening"/><Amount>1.00</Amount></FarePrice>
 </Cell>
 </cells></FareTable>
 </includes></FareTable></FareFrame>`
	if err := feed.ParseFile(strings.NewReader(input)); err != nil {
		t.Fatal(err)
	}
	src := &ctdf.DataSourceReference{DatasetID: "fares", FareVersionID: "candidate", ImportContext: ctx}
	report, err := feed.Import(datasets.DataSet{Identifier: "fares"}, src)
	if err != nil || report.ImportedFareRules != 4 {
		t.Fatalf("imported %d rules, error %v", report.ImportedFareRules, err)
	}
	_, err = db.Collection("fare_versions").InsertOne(ctx, ctdf.FareVersionHead{DatasetID: "fares", ActiveVersionID: "candidate", LinkedScheduleDatasetID: "schedule"})
	if err != nil {
		t.Fatal(err)
	}
	plan, _ := pricingTrip("A", "B")
	plan.RouteItems[0].Journey.OperatorRef = "gb-noc-TEST"
	plans := []ctdf.JourneyPlan{plan}
	for age, want := range map[int]int64{25: 400, 10: 200} {
		addFareQuotes(ctx, plans, "", "", &age, nil)
		q := plans[0].Fare
		pricingExpectTotal(t, q, want)
		if len(q.Alternatives) != 1 || len(q.Exclusions) != 2 {
			t.Fatalf("age %d: %+v", age, q)
		}
	}
}

func TestLineOfferRevisionsAndMergedReferences(t *testing.T) {
	ctx, db := fareTestDatabase(t)
	feed := netex.Fares{SourceNamespace: "bods-feed-5364", SourceOperators: []string{"SCCM"}}
	// Each publication reuses its local IDs. A future revision comes first,
	// and a card-only ticket declares the same adult profile.
	for _, doc := range []struct{ tariff, from, amount, terms string }{
		{"adult", "2027-01-01", "2", ""},
		{"adult", "2026-09-01", "3", ""},
		{"discount", "2026-09-01", "1.50", "Available to Jobcentre Plus Travel Discount Card holders."},
	} {
		input := fmt.Sprintf(`<PublicationDelivery><CompositeFrame id="line1">
<TypeOfFrameRef ref="fxc:UK:DFT:TypeOfFrame_UK_PI_LINE_FARE_OFFER:FXCP"/>
<FareFrame><FrameDefaults><DefaultCurrency>GBP</DefaultCurrency></FrameDefaults>
<FareZone id="a"><ScheduledStopPointRef ref="atco:0500STEVE012"/></FareZone>
<FareZone id="b"><ScheduledStopPointRef ref="atco:0500CCITY528"/></FareZone>
<Tariff id="%s"><validityConditions><ValidBetween><FromDate>%s</FromDate></ValidBetween></validityConditions>
<LineRef ref="1"/><UserProfile id="adult"><UserType>adult</UserType></UserProfile>
<DistanceMatrixElement id="od"><StartTariffZoneRef ref="a"/><EndTariffZoneRef ref="b"/></DistanceMatrixElement></Tariff>
<PreassignedFareProduct id="single"><Name>Single</Name><ProductType>singleTrip</ProductType><Description>%s</Description></PreassignedFareProduct>
<SalesOfferPackage id="paper"><Name>Paper</Name><PreassignedFareProductRef ref="single"/></SalesOfferPackage>
<SalesOfferPackage id="app"><Name>Mobile</Name><PreassignedFareProductRef ref="single"/></SalesOfferPackage>
<FareTable id="table"><UserProfileRef ref="adult"/><PreassignedFareProductRef ref="single"/>
<SalesOfferPackageRef ref="paper"/><SalesOfferPackageRef ref="app"/>
<prices><DistanceMatrixElementPrice id="price"><Amount>%s</Amount><DistanceMatrixElementRef ref="od"/></DistanceMatrixElementPrice></prices>
</FareTable></FareFrame></CompositeFrame></PublicationDelivery>`, doc.tariff, doc.from, doc.terms, doc.amount)
		if err := feed.ParseFile(strings.NewReader(input)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := feed.Import(datasets.DataSet{Identifier: "fares"}, &ctdf.DataSourceReference{DatasetID: "fares", FareVersionID: "v", ImportContext: ctx})
	if err != nil {
		t.Fatal(err)
	}
	for collection, record := range map[string]any{
		"services":      bson.M{"primaryidentifier": "merged", "otheridentifiers": []string{"service"}, "servicename": "1"},
		"fare_versions": ctdf.FareVersionHead{DatasetID: "fares", ActiveVersionID: "v", LinkedScheduleDatasetID: "schedule"},
		"stops":         bson.M{"primaryidentifier": "tmr-stop-current", "otheridentifiers": []string{"tmr-stop-old"}},
	} {
		if _, err := db.Collection(collection).InsertOne(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate a fare snapshot built before the destination stop was re-linked.
	if _, err := db.Collection("fare_locations").UpdateMany(ctx, bson.M{"stoprefs": "gb-atco-0500CCITY528"}, bson.M{"$set": bson.M{"stoprefs": []string{"tmr-stop-old"}}}); err != nil {
		t.Fatal(err)
	}
	plan, _ := pricingTrip("gb-atco-0500STEVE012", "tmr-stop-current")
	item := &plan.RouteItems[0]
	item.Journey.OperatorRef = "gb-noc-SCCM"
	for date, want := range map[string]int64{"2026-12-30": 300, "2027-01-01": 200} {
		item.StartTime, _ = time.Parse(time.DateOnly, date)
		item.ArrivalTime = item.StartTime.Add(20 * time.Minute)
		plans := []ctdf.JourneyPlan{plan}
		addFareQuotes(ctx, plans, "", "", nil, nil)
		q := plans[0].Fare
		pricingExpectTotal(t, q, want)
		if len(q.Alternatives) != 2 {
			t.Fatalf("%s: expected only paper and mobile singles, got %+v", date, q)
		}
	}
}
