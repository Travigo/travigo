package gtfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/fareversion"
)

func TestImportFareDataBestEffortSkipsV2RulesWithoutProducts(t *testing.T) {
	schedule := &Schedule{fileMap: map[string]string{"fare_leg_rules.txt": ""}}
	summary := schedule.importFareDataBestEffort(datasets.DataSet{Identifier: "test-gtfs"}, nil)
	if !summary.ImportFailed {
		t.Fatal("ImportFailed = false, want malformed fare tables to be recorded as a skipped fare import")
	}
	if summary.Present || summary.Products != 0 || summary.Offers != 0 || summary.Rules != 0 {
		t.Fatalf("failed fare import summary = %#v, want no published fare data", summary)
	}
}

func TestV2ImportFiltersProductsAndDependentRules(t *testing.T) {
	dir := t.TempDir()
	g := &Schedule{fileMap: map[string]string{}}
	for name, body := range map[string]string{
		"rider_categories.txt":    "rider_category_id,rider_category_name,is_default_fare_category\nadult,Adult,1\nsenior,Senior,0\nrsa,Rail Staff,0\n",
		"fare_products.txt":       "fare_product_id,fare_product_name,amount,currency,rider_category_id\nstandard,Ordinary single,2.80,GBP,adult\nstandard,Ordinary single,1.40,GBP,senior\nstandard,Ordinary single,0.10,GBP,rsa\nadvanced,Advance Single,0.10,GBP,adult\naddon,Private offer,0.10,GBP,adult\n",
		"fare_leg_rules.txt":      "leg_group_id,fare_product_id\nregular,standard\nrestricted,advanced\n",
		"fare_transfer_rules.txt": "from_leg_group_id,to_leg_group_id,fare_transfer_type,fare_product_id,transfer_count\nregular,restricted,0,,\nregular,regular,0,addon,1\nregular,regular,0,,1\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		g.fileMap[name] = path
	}
	source := &ctdf.DataSourceReference{DatasetID: "test", FareVersionID: "v1"}
	summary, err := g.importGTFSFaresV2(datasets.DataSet{Identifier: "test"}, source, fareversion.NewInsertWriter(source), fareImportSummary{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Products != 2 || summary.Offers != 2 || summary.Riders != 2 || summary.Rules != 1 || summary.Transfers != 1 || summary.ExcludedProducts != 3 || summary.ExcludedRiders != 1 {
		t.Fatalf("unexpected summary: %#v", summary)
	}
}

func TestGTFSFareDetectionIgnoresSharedScheduleTables(t *testing.T) {
	g := &Schedule{fileMap: map[string]string{"networks.txt": "", "areas.txt": ""}}
	summary, err := g.importFareData(datasets.DataSet{Identifier: "test"}, nil)
	if err != nil || summary.Present {
		t.Fatalf("shared tables do not indicate a fare import: summary=%#v err=%v", summary, err)
	}
}
