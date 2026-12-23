// The MongoDB mock captures the actual bulk writes. No server is needed.
package netex

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestNestedFareTablesKeepRidersSeparate(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("adult and child", func(mt *mtest.T) {
		old := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = old })
		for range 10 {
			mt.AddMockResponses(mtest.CreateSuccessResponse())
		}
		input := `<FareFrame><FrameDefaults><DefaultCurrency>GBP</DefaultCurrency></FrameDefaults>
 <UserProfile id="adult"><Name>Adult</Name><UserType>adult</UserType></UserProfile>
 <UserProfile id="child"><Name>Child</Name><UserType>child</UserType></UserProfile>
 <PreassignedFareProduct id="single"><Name>Single</Name><ProductType>singleTrip</ProductType></PreassignedFareProduct>
 <fareTables><FareTable id="all"><pricesFor><PreassignedFareProductRef ref="single"/></pricesFor>
 <includes>
   <FareTable id="a"><pricesFor><UserProfileRef ref="adult"/></pricesFor>
    <cells><Cell><FarePrice id="full"><Amount>4.00</Amount></FarePrice></Cell></cells></FareTable>
   <FareTable id="b"><pricesFor><UserProfileRef ref="child"/></pricesFor>
    <cells><Cell><FarePrice id="half"><Amount>2.00</Amount></FarePrice></Cell></cells></FareTable>
 </includes></FareTable></fareTables></FareFrame>`
		feed := &Fares{SourceOperators: []string{"TEST"}, SourceNamespace: "bods-feed-17"}
		if err := feed.ParseFile(strings.NewReader(input)); err != nil {
			mt.Fatal(err)
		}
		source := &ctdf.DataSourceReference{DatasetID: "fares", FareVersionID: "v1", ImportContext: mt.Context()}
		if _, err := feed.Import(datasets.DataSet{Identifier: "fares"}, source); err != nil {
			mt.Fatal(err)
		}
		amounts := map[string]int64{}
		riders := map[string]string{}
		var rules []ctdf.FareLegRule
		for _, event := range mt.GetAllStartedEvents() {
			if event.CommandName != "insert" {
				continue
			}
			docs, err := event.Command.Lookup("documents").Array().Values()
			if err != nil {
				mt.Fatal(err)
			}
			for _, doc := range docs {
				switch event.Command.Lookup("insert").StringValue() {
				case "fare_offers":
					var offer ctdf.FareOffer
					if err := bson.Unmarshal(doc.Document(), &offer); err != nil {
						mt.Fatal(err)
					}
					amounts[offer.PrimaryIdentifier] = offer.Price.AmountMinor
				case "fare_rider_categories":
					var rider ctdf.FareRiderCategory
					if err := bson.Unmarshal(doc.Document(), &rider); err != nil {
						mt.Fatal(err)
					}
					riders[rider.PrimaryIdentifier] = rider.Name
				case "fare_leg_rules":
					var rule ctdf.FareLegRule
					if err := bson.Unmarshal(doc.Document(), &rule); err != nil {
						mt.Fatal(err)
					}
					rules = append(rules, rule)
				}
			}
		}
		if len(rules) != 2 || len(amounts) != 2 {
			mt.Fatalf("got %d rules and %d offers", len(rules), len(amounts))
		}
		for _, rule := range rules {
			amount := amounts[rule.OfferRef]
			want := map[int64]string{400: "Adult", 200: "Child"}[amount]
			var names []string
			for _, ref := range rule.RiderRefs {
				names = append(names, riders[ref])
			}
			if rule.RiderRef != "" && len(names) == 0 {
				names = append(names, riders[rule.RiderRef])
			}
			if want == "" || len(names) != 1 || names[0] != want {
				mt.Errorf("%dp applies to %v, want only %s", amount, names, want)
			}
		}
	})
}

func TestBODSStandaloneDocuments(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("unnamed rider and prohibited journeys", func(mt *mtest.T) {
		old := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = old })
		for range 10 {
			mt.AddMockResponses(mtest.CreateSuccessResponse())
		}
		feed := Fares{SourceNamespace: "bods-feed-7", SourceOperators: []string{"TEST"}}
		for _, price := range []string{
			`<DistanceMatrixElementPrice id="closed"><IsAllowed>false</IsAllowed><DistanceMatrixElementRef ref="closed"/></DistanceMatrixElementPrice>`,
			`<FarePrice id="open"><Amount>2.000</Amount></FarePrice>`,
		} {
			xml := `<PublicationDelivery><FareFrame>
				<UserProfile id="Pass:UserProfile:anyone"><Name/><UserType>anyone</UserType></UserProfile>
				<PreassignedFareProduct id="single"><Name>Single</Name><ProductType>singleTrip</ProductType></PreassignedFareProduct>
				<FareTable id="table"><pricesFor><PreassignedFareProductRef ref="single"/><UserProfileRef ref="Pass:UserProfile:anyone"/></pricesFor>
				<cells><Cell>` + price + `</Cell></cells></FareTable></FareFrame></PublicationDelivery>`
			body := zippedFareDocument(mt.T, "publication.xml", []byte(xml))
			archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
			if err != nil {
				mt.Fatal(err)
			}
			feed.documents = append(feed.documents, archive.File...)
		}
		report, err := feed.Import(datasets.DataSet{Identifier: "fares"}, &ctdf.DataSourceReference{DatasetID: "fares", FareVersionID: "v1"})
		if err != nil || report.ImportedFareRules != 1 || report.ImportedFareOffers != 1 || feed.fareFrameCount != 2 {
			mt.Fatalf("report=%+v err=%v", report, err)
		}
	})
}
