package rsps5045

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/fareversion"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func flowFile(t testing.TB, rows ...string) *zip.File {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	member, err := w.Create("RJFAF123.FFL")
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(member, "/!! Start of file\n/!! Content type: FFL\n/!! Sequence: 123\n/!! Records: %d\n/!! Generated: 27/11/2026\n/!! Exporter: Travigo\n%s\n/!! End of file (27/11/2026)\n", len(rows), strings.Join(rows, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return archive.File[0]
}

func testFlow(id string) string { return "RF0123456700000000 R" + strings.Repeat(" ", 22) + id }

func TestFlowJoin(t *testing.T) {
	file := flowFile(t, "RT0000001AAA00000100AA", testFlow("0000002"), "RT0000002AAA00000200AA", testFlow("0000001"), "RT0000001AAA00000300AB")
	for _, limit := range []int{1, 10} {
		seen := map[string]int64{}
		err := walkFlowFares(t.Context(), file, limit, func(id string, f flowRecord, row fareRow) error {
			if f.Origin != "0123" || f.Destination != "4567" || f.Direction != "R" {
				t.Fatalf("flow %+v", f)
			}
			seen[id+row.RestrictionCode] += row.AmountPence
			return nil
		})
		if err != nil || len(seen) != 3 || seen["0000001AA"] != 100 || seen["0000001AB"] != 300 || seen["0000002AA"] != 200 {
			t.Fatalf("limit %d: %v, %v", limit, seen, err)
		}
	}
}

func TestFlowJoinRejectsBadRows(t *testing.T) {
	for _, row := range []string{"RT0000002AAA00000100AA", "RT0000001AAA00000x00AA", "RT", "R", "DT0000001AAA00000100AA"} {
		err := walkFlowFares(t.Context(), flowFile(t, testFlow("0000001"), row), 1, func(string, flowRecord, fareRow) error { t.Fatal("unexpected fare"); return nil })
		if err == nil {
			t.Fatalf("accepted %q", row)
		}
	}
}

func TestWriteFlowFaresSharesRestrictionsAndAreas(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("reversible", func(mt *mtest.T) {
		old := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = old })
		for range 4 {
			mt.AddMockResponses(mtest.CreateSuccessResponse())
		}
		source := &ctdf.DataSourceReference{DatasetID: "rail", FareVersionID: "v1", ImportContext: context.Background()}
		record := func(_ string, id string, from, to time.Time) ctdf.FareRecord {
			return ctdf.FareRecord{DatasetID: "rail", FareVersionID: "v1", SourceIdentifier: id, EffectiveFrom: from, EffectiveTo: to, DataSource: source}
		}
		tickets := map[string][]ticketType{"SDS": {{ProductRef: "product-a"}}, "CDS": {{ProductRef: "product-b"}}}
		var report datasets.DataImportReport
		format := &Fares{writers: fareversion.NewInsertWriter(source)}
		file := flowFile(mt, testFlow("0000001"), "RT0000001SDS00000100AA", "RT0000001CDS00000200AA", "RT0000001NPA00000020AA", "RT0000001SDR00000010AA")
		restrictions := map[string][]ctdf.FareRailRestriction{"AA": {{Code: "AA"}}}
		if err := format.writeFlowFares(file, datasets.DataSet{Identifier: "rail"}, source, record, tickets, "adult", nil, nil, nil, nil, restrictions, nil, nil, &report); err != nil {
			mt.Fatal(err)
		}
		if err := format.writers.Flush(); err != nil {
			mt.Fatal(err)
		}
		written := map[string]int{}
		for _, event := range mt.GetAllStartedEvents() {
			if event.CommandName != "insert" {
				mt.Fatalf("unexpected database operation %s", event.CommandName)
			}
			docs, err := event.Command.Lookup("documents").Array().Values()
			if err != nil {
				mt.Fatal(err)
			}
			name := event.Command.Lookup("insert").StringValue()
			written[name] += len(docs)
			if name == "fare_leg_rules" {
				for _, doc := range docs {
					var rule ctdf.FareLegRule
					if err := bson.Unmarshal(doc.Document(), &rule); err != nil {
						mt.Fatal(err)
					}
					c := rule.RailConditions
					if c == nil || len(c.Restrictions) != 0 || len(c.SharedRefs) != 1 || c.SharedRefs[0] != "restriction:AA" {
						mt.Fatalf("unexpected conditions %+v", c)
					}
				}
			}
		}
		if written["fare_locations"] != 2 || written["fare_offers"] != 2 || written["fare_leg_rules"] != 4 || written["fare_rail_conditions"] != 1 {
			mt.Fatalf("unexpected writes %v", written)
		}
	})
}
