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
