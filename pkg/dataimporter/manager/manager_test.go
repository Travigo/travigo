package manager

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestCanPrepareDatasetSource(t *testing.T) {
	remote := &datasets.DataSet{Identifier: "feed", Format: datasets.DataSetFormatGTFSSchedule, Source: "https://example.test/feed.zip"}
	if !CanPrepareDatasetSource(remote) {
		t.Fatal("remote static GTFS source should be preparable")
	}
	for _, format := range []datasets.DataSetFormat{datasets.DataSetFormatNationalRailTOC, datasets.DataSetFormatCIF} {
		nationalRail := *remote
		nationalRail.Format = format
		nationalRail.SourceAuthentication = &datasets.SourceAuthentication{Custom: "gb-nationalrail-login"}
		if !CanPrepareDatasetSource(&nationalRail) {
			t.Fatalf("National Rail format %s should be preparable", format)
		}
	}
	local := *remote
	local.Source = "/tmp/feed.zip"
	if CanPrepareDatasetSource(&local) {
		t.Fatal("local source should not be preparable")
	}
	realtime := *remote
	realtime.ImportDestination = datasets.ImportDestinationRealtimeQueue
	if CanPrepareDatasetSource(&realtime) {
		t.Fatal("realtime source should not be preparable")
	}
	specific := *remote
	specific.ImportDestination = datasets.ImportDestinationSpecificRunner
	if CanPrepareDatasetSource(&specific) {
		t.Fatal("specific runner source should not be preparable")
	}
}

func TestImportScheduleSkipsMatchingPublisherVersion(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for _, test := range []struct {
		name          string
		storedVersion string
		version       string
		force         bool
		skip          bool
	}{
		{name: "same version and different archive hash", storedVersion: "v2", version: "v2", skip: true},
		{name: "changed version", storedVersion: "v2", version: "v3"},
		{name: "missing version"},
		{name: "forced import", storedVersion: "v2", version: "v2", force: true},
	} {
		mt.Run(test.name, func(mt *mtest.T) {
			previousDB := database.Instance
			database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
			mt.Cleanup(func() { database.Instance = previousDB })

			dir := mt.TempDir()
			mt.Setenv("TMPDIR", dir)
			source := filepath.Join(dir, "feed.zip")
			file, err := os.Create(source)
			if err != nil {
				mt.Fatal(err)
			}
			archive := zip.NewWriter(file)
			info, err := archive.Create("feed_info.txt")
			if err != nil {
				mt.Fatal(err)
			}
			if _, err := io.WriteString(info, "\uFEFFfeed_publisher_name,feed_version\r\n\"Test, Transit\",\""+test.version+"\"\r\n"); err != nil {
				mt.Fatal(err)
			}
			if err := archive.Close(); err != nil {
				mt.Fatal(err)
			}
			if err := file.Close(); err != nil {
				mt.Fatal(err)
			}

			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch, bson.D{
				{Key: "dataset", Value: "test-feed"},
				{Key: "hash", Value: "previous-archive-hash"},
				{Key: "datasetprovidedversion", Value: test.storedVersion},
			}))
			err = ImportDataset(&datasets.DataSet{
				Identifier: "test-feed",
				Format:     datasets.DataSetFormatGTFSSchedule,
				Source:     source,
			}, test.force, false)
			// This ZIP contains only metadata, so attempting a schedule import fails.
			if (err == nil) != test.skip {
				mt.Fatalf("ImportDataset() error = %v, want skip = %t", err, test.skip)
			}
			events := mt.GetAllStartedEvents()
			if len(events) != 1 || events[0].CommandName != "find" {
				mt.Fatalf("expected only the dataset version lookup, got %v", events)
			}
		})
	}
}

func TestPendingGTFSTransfersBypassFreshDatasetSkip(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("retry quarantined feed", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch,
			bson.D{{Key: "dataset", Value: "feed"}, {Key: "lastmodified", Value: time.Now()},
				{Key: "departuregraphtransferpending", Value: "failed:active:old"}}))
		err := ImportDataset(&datasets.DataSet{
			Identifier: "feed", Format: datasets.DataSetFormatGTFSSchedule,
			Source: filepath.Join(mt.TempDir(), "missing.zip"), RefreshInterval: 24 * time.Hour,
		}, false, false)
		if err == nil {
			mt.Fatal("pending transfer import was skipped")
		}
	})
}

func TestPreparePendingGTFSTransfersBypassesAllSourceSkips(t *testing.T) {
	const payload = "same feed"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			t.Error("pending publication must use an unconditional request")
		}
		_, _ = io.WriteString(w, payload)
	}))
	defer server.Close()
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("pending feed", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		sum := sha256.Sum256([]byte(payload))
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch,
			bson.D{{Key: "dataset", Value: "feed"}, {Key: "lastmodified", Value: time.Now()},
				{Key: "hash", Value: hex.EncodeToString(sum[:])}, {Key: "etag", Value: "old"},
				{Key: "departuregraphtransferpending", Value: "failed:active:old"}}))
		file, err := os.Create(filepath.Join(mt.TempDir(), "feed"))
		if err != nil {
			mt.Fatal(err)
		}
		defer file.Close()
		ready, _, err := PrepareDatasetSource(mt.Context(), &datasets.DataSet{
			Identifier: "feed", Format: datasets.DataSetFormatGTFSSchedule, Source: server.URL, RefreshInterval: 24 * time.Hour,
		}, false, file)
		if err != nil || !ready {
			mt.Fatalf("pending source ready=%t err=%v", ready, err)
		}
	})
}

func TestFilterImportReportOnlyIncludesSupportedObjects(t *testing.T) {
	report := filterImportReport(datasets.DataImportReport{
		ImportedStops:           1,
		ImportedStopGroups:      2,
		ImportedServices:        3,
		ImportedJourneys:        4,
		ImportedJourneyTracks:   7,
		ImportedOperators:       5,
		ImportedOperationGroups: 6,
	}, datasets.SupportedObjects{
		StopGroups:     true,
		Services:       true,
		Journeys:       true,
		JourneyTracks:  true,
		OperatorGroups: true,
	})

	if report.ImportedStops != 0 || report.ImportedStopGroups != 2 || report.ImportedServices != 3 || report.ImportedJourneys != 4 || report.ImportedJourneyTracks != 7 || report.ImportedOperators != 0 || report.ImportedOperationGroups != 6 {
		t.Fatalf("unexpected filtered report: %+v", report)
	}
}

func TestFilterImportReportPreservesFareFailureOnlyWhenSupported(t *testing.T) {
	failedReport := datasets.DataImportReport{FareDataImportFailed: true}
	if report := filterImportReport(failedReport, datasets.SupportedObjects{Fares: true}); !report.FareDataImportFailed {
		t.Fatal("supported fare import failure was cleared from the report")
	}
	if report := filterImportReport(failedReport, datasets.SupportedObjects{}); report.FareDataImportFailed {
		t.Fatal("unsupported fare import failure was retained in the report")
	}
}

func TestTfLRouteTracksIsARegisteredBatchDataset(t *testing.T) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir("../../.."); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(workingDirectory)

	dataset, err := GetDataset("gb-tfl-route-tracks")
	if err != nil {
		t.Fatal(err)
	}
	if dataset.Format != datasets.DataSetFormatTfLRouteTracks {
		t.Fatalf("format = %q", dataset.Format)
	}
	if dataset.ImportDestination != "" {
		t.Fatalf("import destination = %q, want normal database import", dataset.ImportDestination)
	}
	if dataset.DatasetSize != "enrichment" || !dataset.SupportedObjects.JourneyTracks {
		t.Fatalf("dataset is not configured as a journey-track enrichment import: %+v", dataset)
	}
	if dataset.RefreshInterval != 7*24*time.Hour {
		t.Fatalf("refresh interval = %s, want 168h", dataset.RefreshInterval)
	}
}

func TestOSMRailTracksIsARegisteredBatchDataset(t *testing.T) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir("../../.."); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(workingDirectory)

	dataset, err := GetDataset("global-openstreetmap-gb-national-rail-tracks")
	if err != nil {
		t.Fatal(err)
	}
	if dataset.Format != datasets.DataSetFormatOSMRailTracks {
		t.Fatalf("format = %q", dataset.Format)
	}
	if dataset.DatasetSize != "journey-enrichment" || !dataset.SupportedObjects.JourneyTracks {
		t.Fatalf("dataset is not configured as a journey-track enrichment import: %+v", dataset)
	}
	if dataset.LinkedDataset != "gb-nationalrail-timetable" {
		t.Fatalf("linked dataset = %q", dataset.LinkedDataset)
	}
	if dataset.RefreshInterval != 7*24*time.Hour {
		t.Fatalf("refresh interval = %s, want 168h", dataset.RefreshInterval)
	}
}

func TestTravelineOperatorMetadataOverridesAreScopedToExactOperators(t *testing.T) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir("../../.."); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(workingDirectory)

	dataset, err := GetDataset("gb-traveline-noc")
	if err != nil {
		t.Fatal(err)
	}
	apply := func(operator *ctdf.Operator) {
		t.Helper()
		matched := false
		for _, rule := range dataset.OperatorMetadata {
			if !rule.Matches("noc", operator.PrimaryIdentifier) {
				continue
			}
			if rule.Matches("other", operator.PrimaryIdentifier) || rule.Matches("noc", "gb-nocid-unrelated") {
				t.Fatalf("override for %s matched an unrelated dataset or operator", operator.PrimaryIdentifier)
			}
			matched = true
			rule.Apply(operator)
		}
		if !matched {
			t.Fatalf("missing override for %s", operator.PrimaryIdentifier)
		}
	}
	goNorthWest := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-138306", Regions: []string{"UK:REGION:NORTHWEST", "UK:REGION:EASTMIDLANDS", "UK:REGION:NORTHWEST"}}
	apply(goNorthWest)
	if !slices.Equal(goNorthWest.Regions, []string{"UK:REGION:NORTHWEST"}) {
		t.Errorf("Go North West regions = %v, want a single North West region", goNorthWest.Regions)
	}
	for _, id := range []string{"gb-nocid-135887", "gb-nocid-135888"} {
		operator := &ctdf.Operator{PrimaryIdentifier: id, Website: "http://www.centrebus.info", Email: "help@centrebus.com", PhoneNumber: "01164105050", Address: "43 Wenlock Way, Leicester, LE4 9HU"}
		apply(operator)
		if operator.Website != "https://www.centrebus.info/" || operator.Email != "help@centrebus.co.uk" || operator.PhoneNumber != "0116 410 5050" || operator.Address != "Customer Services Team, 43 Wenlock Way, Leicester, LE4 9HU" {
			t.Errorf("Centrebus override for %s = %+v", id, operator)
		}
	}
	citylink := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-137625", PhoneNumber: "08705505050"}
	apply(citylink)
	if citylink.PhoneNumber != "0141 352 4444" {
		t.Errorf("Citylink phone = %q, want 0141 352 4444", citylink.PhoneNumber)
	}
	lothian := &ctdf.Operator{
		PrimaryIdentifier: "gb-nocid-137004",
		Regions:           []string{"UK:REGION:NORTHEAST", "UK:REGION:SCOTLAND"},
	}
	apply(lothian)
	if len(lothian.Regions) != 1 || lothian.Regions[0] != "UK:REGION:SCOTLAND" {
		t.Errorf("Lothian regions = %v, want only Scotland", lothian.Regions)
	}
	if lothian.Website != "https://www.lothianbuses.com/" || lothian.PhoneNumber != "01315556363" || lothian.Address != "55 Annandale Street, Edinburgh EH7 4AZ" || len(lothian.OtherNames) != 1 || lothian.OtherNames[0] != "Lothian Buses Limited" {
		t.Errorf("Lothian metadata override = %+v", lothian)
	}
	flixbus := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-138393"}
	apply(flixbus)
	if flixbus.Email != "info@flixbus.co.uk" || flixbus.PhoneNumber != "+44 (0)1491 502156" || flixbus.Address == "" {
		t.Errorf("FlixBus contact override = %+v", flixbus)
	}
	nationalExpress := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-137214", Website: "http://www.nationalexpress.com"}
	apply(nationalExpress)
	if nationalExpress.Website != "https://www.nationalexpress.com" || nationalExpress.PhoneNumber != "03717 81 81 81" || nationalExpress.Address != "National Express House, Birmingham Coach Station, Mill Lane, Digbeth, Birmingham B5 6DD" || nationalExpress.Email != "" {
		t.Errorf("National Express contact override = %+v", nationalExpress)
	}
	prestonBus := &ctdf.Operator{
		PrimaryIdentifier: "gb-nocid-137430",
		Website:           "http://www.prestonbus.co.uk/",
		Email:             "customer.care@prestonbus.co.uk",
		PhoneNumber:       "01772253671",
		Regions:           []string{"UK:REGION:YORKSHIRE", "UK:REGION:NORTHWEST", "UK:REGION:NORTHWEST"},
	}
	apply(prestonBus)
	if prestonBus.Website != "https://www.prestonbus.co.uk/" || prestonBus.Email != "customer.care@rotala.co.uk" || prestonBus.PhoneNumber != "01772 253 671" || prestonBus.Address != "Preston Bus Limited, 221 Deepdale Road, Preston, PR1 6NY" || prestonBus.SocialMedia["Twitter"] != "@PrestonBus" {
		t.Errorf("Preston Bus metadata override = %+v", prestonBus)
	}
	if !slices.Equal(prestonBus.Regions, []string{"UK:REGION:NORTHWEST"}) {
		t.Errorf("Preston Bus regions = %v, want only North West", prestonBus.Regions)
	}
	stagecoach := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-136332", Address: "Customer Services, FREEPOST STAGECOACH"}
	apply(stagecoach)
	if stagecoach.Website != "https://www.stagecoachbus.com/about/east-scotland" || stagecoach.Email != "customer.services@stagecoachbus.com" || stagecoach.PhoneNumber != "0345 241 8000" {
		t.Errorf("Stagecoach East Scotland contact override = %+v", stagecoach)
	}
	if stagecoach.Address != "10 Dunkeld Road, Perth, PH1 5TW" {
		t.Errorf("Stagecoach address override: %q", stagecoach.Address)
	}
	wantOtherNames := []string{"Fife Scottish Omnibuses Limited", "Stagecoach in Fife", "Stagecoach in Perth", "Stagecoach Strathtay", "Rennies Coaches"}
	if !slices.Equal(stagecoach.OtherNames, wantOtherNames) {
		t.Errorf("Stagecoach alternate names = %v, want %v", stagecoach.OtherNames, wantOtherNames)
	}
	if len(stagecoach.Regions) != 1 || stagecoach.Regions[0] != "UK:REGION:SCOTLAND" {
		t.Errorf("Stagecoach East Scotland regions = %v, want only Scotland", stagecoach.Regions)
	}
	westMidlands := &ctdf.Operator{
		PrimaryIdentifier: "gb-nocid-138032",
		OtherIdentifiers:  []string{"gb-noc-TCVW", "gb-noc-TNXB"},
		PrimaryName:       "National Express West Midlands",
		OtherNames:        []string{"West Midlands Travel Ltd", "National Express Coventry", "Travel Coventry", "Birmingham Services"},
	}
	apply(westMidlands)
	wantWestMidlandsNames := []string{"National Express West Midlands", "West Midlands Travel Ltd", "National Express Coventry", "Travel Coventry", "Birmingham Services"}
	if !slices.Equal(westMidlands.OtherNames, wantWestMidlandsNames) {
		t.Errorf("West Midlands alternate names = %v, want %v", westMidlands.OtherNames, wantWestMidlandsNames)
	}
	if westMidlands.PrimaryName != "West Midlands Bus" {
		t.Errorf("West Midlands primary name = %q, want West Midlands Bus", westMidlands.PrimaryName)
	}
	if westMidlands.PrimaryIdentifier != "gb-nocid-138032" || !slices.Equal(westMidlands.OtherIdentifiers, []string{"gb-noc-TCVW", "gb-noc-TNXB"}) {
		t.Errorf("West Midlands identity identifiers changed by metadata override: %+v", westMidlands)
	}
	goNorthEast := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-136485", Website: "http://www.gonortheast.co.uk/", Address: "Customer Services Team, FREEPOST NT2674, Gateshead NE8 1BR"}
	apply(goNorthEast)
	if goNorthEast.Website != "https://www.gonortheast.co.uk" || goNorthEast.PhoneNumber != "0191 420 5050" || goNorthEast.Address != "Go North East, Customer Services, 117 Queen Street, Gateshead, Tyne and Wear, NE8 2UA" || goNorthEast.Email != "" {
		t.Errorf("Go North East contact override = %+v", goNorthEast)
	}
	beeNetwork := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-138528"}
	apply(beeNetwork)
	if beeNetwork.Website != "https://tfgm.com/the-bee-network" || beeNetwork.Email != "hello@beenetwork.com" || beeNetwork.PhoneNumber != "0161 244 1000" || beeNetwork.Address != "Transport for Greater Manchester, 2 Piccadilly Place, Manchester, M1 3BG" || beeNetwork.SocialMedia["Twitter"] != "@beenetwork" {
		t.Errorf("Bee Network contact override = %+v", beeNetwork)
	}
	nct := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-137284", Website: "http://www.nctx.co.uk", Address: "Lower Parliament Street, Nottingham NG1 1GG"}
	apply(nct)
	if nct.Website != "https://www.nctx.co.uk" || nct.Address != "Nottingham City Transport, NCT Travel Centre, 28-30 Lister Gate, Nottingham, NG1 7DD" {
		t.Errorf("Nottingham City Transport override = %+v", nct)
	}
	if nct.Email != "" || nct.PhoneNumber != "" {
		t.Error("Nottingham City Transport override changed unrelated contact fields or matched an unrelated record")
	}
	arrivaNorthWest := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-135637"}
	apply(arrivaNorthWest)
	if arrivaNorthWest.Website != "https://www.arrivabus.co.uk/locations/north-west" || arrivaNorthWest.PhoneNumber != "0344 800 44 11" || arrivaNorthWest.Address != "Arriva Customer Services, 487 Dunstable Road, FREEPOST ANG7624, Luton, Bedfordshire, LU4 8DS" {
		t.Errorf("Arriva North West override = %+v", arrivaNorthWest)
	}
	if arrivaNorthWest.Email != "customerservice@arriva.co.uk" {
		t.Error("Arriva North West email override mismatch")
	}
	arrivaMidlands := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-135638"}
	apply(arrivaMidlands)
	if arrivaMidlands.Website != "https://www.arrivabus.co.uk/locations/midlands" || arrivaMidlands.PhoneNumber != "0344 800 44 11" || arrivaMidlands.Address != "Arriva Customer Services, 487 Dunstable Road, FREEPOST ANG7624, Luton, Bedfordshire, LU4 8DS" {
		t.Errorf("Arriva Midlands override = %+v", arrivaMidlands)
	}
	if arrivaMidlands.Email != "customerservice@arriva.co.uk" {
		t.Error("Arriva Midlands email override mismatch")
	}
	for _, tc := range []struct {
		id, website, address, phone string
	}{
		{"gb-nocid-136340", "", "First West of England Ltd, Enterprise House, Easton Road, Bristol, BS5 0DZ", ""},
		{"gb-nocid-136351", "https://www.firstbus.co.uk/essex", "First Essex Buses Limited, First Bus, Westway, Chelmsford, Essex CM1 3AR", "0345 646 0707"},
		{"gb-nocid-136354", "https://www.firstbus.co.uk/wessex-dorset-south-somerset", "", ""},
	} {
		operator := &ctdf.Operator{PrimaryIdentifier: tc.id}
		apply(operator)
		if operator.Website != tc.website || operator.Address != tc.address || operator.Email != "" || operator.PhoneNumber != tc.phone {
			t.Errorf("First Bus override for %s = %+v", tc.id, operator)
		}
	}
	diamondNorthWest := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-136521", Website: "http://www.diamondbusnorthwest.co.uk/", Email: "comments@diamondbuses.com"}
	apply(diamondNorthWest)
	if diamondNorthWest.Website != "https://www.diamondbuses.com/north-west/" || diamondNorthWest.Email != "commentsdiamondbusnorthwest@rotala.co.uk" || diamondNorthWest.PhoneNumber != "01204 937 535" || diamondNorthWest.Address != "Customer Services, Diamond Bus North West, 13 Silverwell Street, Bolton, BL1 1PP" || diamondNorthWest.SocialMedia["Twitter"] != "@DiamondBusNW" {
		t.Errorf("Diamond Bus North West override = %+v", diamondNorthWest)
	}
	cardiffBus := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-135848", Website: "http://www.cardiffbus.com"}
	apply(cardiffBus)
	if cardiffBus.Website != "https://www.cardiffbus.com" || cardiffBus.Address != "Cardiff Bus, Leckwith Depot & Offices, Sloper Road, Leckwith, Cardiff, CF11 8TB" {
		t.Errorf("Cardiff Bus override = %+v", cardiffBus)
	}
	if cardiffBus.Email != "" || cardiffBus.PhoneNumber != "" || cardiffBus.SocialMedia != nil {
		t.Error("Cardiff Bus override changed existing contact details or matched an unrelated record")
	}
	stagecoachSouthWales := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-137469", Website: "http://www.stagecoachbus.com/regional-help-and-contact/south-wales", Email: "southwales.enquiries@stagecoachbus.com", PhoneNumber: "03452418000", Address: "", SocialMedia: map[string]string{"Twitter": "@StagecoachWales"}}
	apply(stagecoachSouthWales)
	if stagecoachSouthWales.Website != "https://www.stagecoachbus.com/about/south-wales" || stagecoachSouthWales.Email != "southwales.enquiries@stagecoachbus.com" || stagecoachSouthWales.PhoneNumber != "03452418000" || stagecoachSouthWales.Address != "" || stagecoachSouthWales.SocialMedia["Twitter"] != "@StagecoachWales" {
		t.Errorf("Stagecoach South Wales override = %+v", stagecoachSouthWales)
	}
	unibus := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-138286", Website: "https://www.unibuses.co.uk", Email: "managersmailbox@bluestarbus.co.uk", PhoneNumber: "01202338420", Address: "Barton Park, FREEPOST SO3313, Eastleigh"}
	apply(unibus)
	if unibus.Website != "https://www.unibuses.co.uk" || unibus.Email != "enquiries@morebus.co.uk" || unibus.PhoneNumber != "01202 338 420" || unibus.Address != "Go South Coast Ltd, Customer Services Manager, Towngate House, 2-8 Parkstone Road, Poole, BH15 2PR" {
		t.Errorf("Unibus override = %+v", unibus)
	}
	stagecoachEastMidlands := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-136971", Website: "http://www.stagecoachbus.com/regional-help-and-contact/east-midlands", Email: "eastmidlands.enquiries@stagecoachbus.com", PhoneNumber: "03452418000", Address: "Warneford House, Runcorn Road, Lincoln LN6 3QP", SocialMedia: map[string]string{"Twitter": "@StagecoachEMid"}}
	apply(stagecoachEastMidlands)
	if stagecoachEastMidlands.Website != "https://www.stagecoachbus.com/about/east-midlands" || stagecoachEastMidlands.Email != "eastmidlands.enquiries@stagecoachbus.com" || stagecoachEastMidlands.PhoneNumber != "0345 241 8000" || stagecoachEastMidlands.Address != "Stagecoach East Midlands, Warneford House, Runcorn Road, Lincoln LN6 3QP" || stagecoachEastMidlands.SocialMedia["Twitter"] != "@StagecoachEMid" {
		t.Errorf("Stagecoach East Midlands override = %+v", stagecoachEastMidlands)
	}
	stagecoachSouthEast := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-136221", Website: "http://www.stagecoachbus.com/regional-help-and-contact/south-east", Email: "southeast.enquiries@stagecoachbus.com", PhoneNumber: "03452418000", SocialMedia: map[string]string{"Twitter": "@StagecoachSE"}}
	apply(stagecoachSouthEast)
	if stagecoachSouthEast.Website != "https://www.stagecoachbus.com/about/south-east" || stagecoachSouthEast.Email != "customer.services@stagecoachbus.com" || stagecoachSouthEast.PhoneNumber != "0345 241 8000" || stagecoachSouthEast.Address != "East Kent Road Car Co Ltd, One Stockport Exchange, 20 Railway Road, Stockport, SK1 3SW" || stagecoachSouthEast.SocialMedia["Twitter"] != "@StagecoachSE" {
		t.Errorf("Stagecoach South East override = %+v", stagecoachSouthEast)
	}
	stagecoachMerseyside := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-136477", Website: "https://www.stagecoachbus.com/regional-help-and-contact/merseyside-and-south-lancashire", Email: "enquiries.merseyside@stagecoachbus.com", PhoneNumber: "03452418000", Address: "Head Office, Gillmoss Bus Depot, East Lancashire Road, Liverpool L11 0BB"}
	apply(stagecoachMerseyside)
	if stagecoachMerseyside.Website != "https://www.stagecoachbus.com/about/merseyside-and-south-lancashire" || stagecoachMerseyside.Email != "enquiries.merseyside@stagecoachbus.com" || stagecoachMerseyside.PhoneNumber != "0345 241 8000" || stagecoachMerseyside.Address != "Customer Services, FREEPOST STAGECOACH" {
		t.Fatalf("Stagecoach Merseyside and South Lancashire override = %+v", stagecoachMerseyside)
	}
	stagecoachManchester := &ctdf.Operator{PrimaryIdentifier: "gb-nocid-136515", Website: "http://www.stagecoachbus.com/regional-help-and-contact/greater-manchester", Email: "manchester.enquiries@stagecoachbus.com", PhoneNumber: "03452418000", Address: "Hyde Road, Manchester M12 6JS"}
	apply(stagecoachManchester)
	if stagecoachManchester.Website != "https://www.stagecoachbus.com/about/manchester" || stagecoachManchester.Email != "manchester.enquiries@stagecoachbus.com" || stagecoachManchester.PhoneNumber != "0161 244 1000" || stagecoachManchester.Address != "Greater Manchester Buses South Limited, One Stockport Exchange, 20 Railway Road, Stockport, Cheshire, SK1 3SW" {
		t.Fatalf("Stagecoach Manchester override = %+v", stagecoachManchester)
	}
}

func TestShouldSkipFreshDataset(t *testing.T) {
	now := time.Date(2026, time.July, 23, 12, 0, 0, 0, time.UTC)
	dataset := &datasets.DataSet{RefreshInterval: 7 * 24 * time.Hour}

	tests := []struct {
		name    string
		version *ctdf.DatasetVersion
		force   bool
		want    bool
	}{
		{
			name:    "fresh version",
			version: &ctdf.DatasetVersion{LastModified: now.Add(-6 * 24 * time.Hour)},
			want:    true,
		},
		{
			name:    "version exactly due",
			version: &ctdf.DatasetVersion{LastModified: now.Add(-7 * 24 * time.Hour)},
		},
		{
			name:    "stale version",
			version: &ctdf.DatasetVersion{LastModified: now.Add(-8 * 24 * time.Hour)},
		},
		{
			name:    "forced fresh version",
			version: &ctdf.DatasetVersion{LastModified: now.Add(-time.Hour)},
			force:   true,
		},
		{
			name: "no version",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldSkipFreshDataset(dataset, test.version, test.force, now); got != test.want {
				t.Fatalf("shouldSkipFreshDataset() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestTempDownloadFileReturnsTLSFailure(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()

	_, _, _, err := tempDownloadFile(&datasets.DataSet{Source: server.URL}, "")
	if err == nil {
		t.Fatal("tempDownloadFile() error = nil, want TLS error")
	}
}

func TestTempDownloadFileReturnsHTTPFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(503)
	}))
	defer server.Close()

	_, _, _, err := tempDownloadFile(&datasets.DataSet{Source: server.URL}, "")
	if err == nil {
		t.Fatal("tempDownloadFile() error = nil, want HTTP error")
	}
}

func TestTransXChangeBundleMembers(t *testing.T) {
	archive := &zip.Reader{}
	for _, name := range []string{"TxC/", "TxC/custom_stops.csv", "guide.docx", "TxC/coach.xml", "TxC/extra.XML"} {
		archive.File = append(archive.File, &zip.File{FileHeader: zip.FileHeader{Name: name}})
	}
	if got := bundleMembers(archive, datasets.DataSetFormatTransXChange); !slices.Equal(got, archive.File[3:]) {
		t.Fatalf("expected only both XML members, got %v", got)
	}
	if got := bundleMembers(archive, datasets.DataSetFormatGTFSSchedule); !slices.Equal(got, archive.File[1:]) {
		t.Fatal("other bundle formats must retain all files")
	}
}

func TestKingCountyAlertsRequireRealtimeQueue(t *testing.T) {
	t.Chdir("../../..")
	dataset, err := GetDataset("us-wa-king-county-metro-gtfs-alerts")
	if err != nil {
		t.Fatal(err)
	}
	if dataset.ImportDestination != datasets.ImportDestinationRealtimeQueue {
		t.Fatal("alerts must run in realtime importer")
	}
	dataset.ImportDestination = ""
	if _, err := createDatasetFormat(&dataset); err == nil {
		t.Fatal("accepted GTFS realtime without queue")
	}
}

func TestLargeGTFSPreparationRetriesInterruptedDownload(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("replace partial file", func(mt *mtest.T) {
		previous := database.Instance
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		mt.Cleanup(func() { database.Instance = previous })
		mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+".dataset_versions", mtest.FirstBatch))
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				w.Header().Set("Content-Length", "100")
				_, _ = io.WriteString(w, "partial response longer than replacement")
				return
			}
			w.Header().Set("ETag", "new")
			_, _ = io.WriteString(w, "complete")
		}))
		defer server.Close()
		f, err := os.CreateTemp(mt.TempDir(), "feed")
		if err != nil {
			mt.Fatal(err)
		}
		defer f.Close()
		feed := &datasets.DataSet{Identifier: "feed", Format: datasets.DataSetFormatGTFSSchedule, DatasetSize: "large", Source: server.URL}
		ready, tag, err := PrepareDatasetSource(mt.Context(), feed, false, f)
		if err != nil || !ready || tag != "new" || requests.Load() != 2 {
			mt.Fatalf("ready=%v tag=%q requests=%d err=%v", ready, tag, requests.Load(), err)
		}
		body, err := os.ReadFile(f.Name())
		if err != nil || string(body) != "complete" {
			mt.Fatalf("body=%q err=%v", body, err)
		}
	})
}
