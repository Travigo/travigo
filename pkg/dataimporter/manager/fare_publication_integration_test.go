package manager

import (
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
)

func TestGTFSFailedFareBatchPreservesActiveVersion(t *testing.T) {
	db := integrationMongoDB(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gtfs.zip")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	archive := zip.NewWriter(file)
	// More than one batch ensures some candidate records reach MongoDB before
	// the final product fails. Its identifier is absent from all leg rules.
	var products strings.Builder
	products.WriteString("fare_product_id,fare_product_name,amount,currency\n")
	for i := range 501 {
		fmt.Fprintf(&products, "p%d,Single %d,2.50,GBP\n", i, i)
	}
	for name, contents := range map[string]string{
		"agency.txt":         "agency_id,agency_name,agency_url,agency_timezone\na,Test,https://example.org,Europe/London\n",
		"routes.txt":         "route_id,agency_id,route_short_name,route_type\nr,a,R,3\n",
		"stops.txt":          "stop_id,stop_name,stop_lat,stop_lon\ns,Test,52,0\n",
		"calendar.txt":       "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n",
		"trips.txt":          "route_id,service_id,trip_id\n",
		"stop_times.txt":     "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n",
		"fare_products.txt":  products.String(),
		"fare_leg_rules.txt": "leg_group_id,fare_product_id\ng,p0\n",
	} {
		member, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	dataset := &datasets.DataSet{Identifier: "transfer-feed", Provider: datasets.Provider{Name: "Fixture"}, Format: datasets.DataSetFormatGTFSSchedule, Source: path, SupportedObjects: datasets.SupportedObjects{Fares: true}}
	if err := ImportDataset(dataset, true, false); err != nil {
		t.Fatal(err)
	}
	head := func() ctdf.FareVersionHead {
		var head ctdf.FareVersionHead
		if err := db.Collection("fare_versions").FindOne(ctx, bson.M{"datasetid": dataset.Identifier}).Decode(&head); err != nil {
			t.Fatal(err)
		}
		return head
	}
	published := head().ActiveVersionID
	if published == "" {
		t.Fatal("initial import did not publish fares")
	}
	if err := db.RunCommand(ctx, bson.D{{Key: "collMod", Value: "fare_products"}, {Key: "validator", Value: bson.M{"name": bson.M{"$ne": "Single 500"}}}}).Err(); err != nil {
		t.Fatal(err)
	}
	// The timetable is allowed to finish when its optional fares fail.
	if err := ImportDataset(dataset, true, false); err != nil {
		t.Fatal(err)
	}
	if got := head(); got.ActiveVersionID != published || got.StagingFareVersionID != "" {
		t.Fatalf("failed batch changed fare head: %+v", got)
	}
	for _, name := range []string{"fare_products", "fare_offers", "fare_tariffs", "fare_leg_rules"} {
		n, err := db.Collection(name).CountDocuments(ctx, bson.M{"datasetid": dataset.Identifier, "fareversionid": bson.M{"$ne": published}})
		if err != nil || n != 0 {
			t.Fatalf("%s retained %d failed candidate records: %v", name, n, err)
		}
	}
	n, err := db.Collection("fare_products").CountDocuments(ctx, bson.M{"datasetid": dataset.Identifier, "fareversionid": published})
	if err != nil || n != 501 {
		t.Fatalf("published catalogue contains %d products: %v", n, err)
	}
}
