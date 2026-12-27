package gtfs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"go.mongodb.org/mongo-driver/bson"
)

func TestGTFSStopEvidence(t *testing.T) {
	out := map[string]stopEvidence{}
	for _, mode := range []ctdf.TransportType{ctdf.TransportTypeRail, ctdf.TransportTypeBus, ctdf.TransportTypeRail} {
		collectStopEvidence(out, map[string]Stop{"a": {Parent: "b"}}, []StopTime{{StopID: "a"}}, &ctdf.Service{TransportType: mode, ServiceName: "12"})
	}
	require.Equal(t, out["a"], out["b"])
	require.Equal(t, []ctdf.TransportType{ctdf.TransportTypeBus, ctdf.TransportTypeRail}, out["a"].modes)
	raw, err := bson.Marshal(rawGTFSStop{Stop: &ctdf.Stop{PrimaryIdentifier: "a", TransportTypes: out["a"].modes}, LinkServices: out["a"].services})
	require.NoError(t, err)
	var s struct {
		PrimaryIdentifier string
		LinkServices      []string
	}
	require.NoError(t, bson.Unmarshal(raw, &s))
	require.Equal(t, "a", s.PrimaryIdentifier)
	require.Equal(t, []string{"12"}, s.LinkServices)
}

func TestScheduleStopEvidenceRefresh(t *testing.T) {
	db := scheduleTestDB(t)
	dir := t.TempDir()
	created := time.Unix(1234, 0).UTC()
	for _, fields := range []string{"N-bound,A,p", ",,"} {
		name := "High Street N-bound"
		if fields == ",," {
			name = ""
		}
		files := map[string]string{
			"translations.txt": "table_name,field_name,language,translation,record_id,field_value\nstops,stop_name,en,Market Street Southbound,b,\nstops,stop_name,en,Central Station,,Station\n",
			"agency.txt":       "agency_id,agency_name,agency_timezone\nx,Example,Europe/London\n",
			"routes.txt":       "agency_id,route_id,route_short_name,route_type\nx,r,12,3\n",
			"trips.txt":        "route_id,service_id,trip_id,direction_id\nr,w,t,1\n",
			"stop_times.txt":   "trip_id,stop_id,stop_sequence,arrival_time,departure_time\nt,a,1,10:00:00,10:00:00\nt,b,2,10:01:00,10:01:00\n",
			"stops.txt":        "stop_id,stop_name,stop_lat,stop_lon,location_type,stop_desc,platform_code,parent_station\na," + name + ",51,1,0," + fields + "\nb,Market,51.1,1,0,,,\np,Station,51,1,1,,,\n",
		}
		g := Schedule{fileMap: map[string]string{}}
		for filename, data := range files {
			name := filepath.Join(dir, filename)
			require.NoError(t, os.WriteFile(name, []byte(data), 0600))
			g.fileMap[filename] = name
		}
		_, err := g.Import(datasets.DataSet{Identifier: "fixture", SupportedObjects: datasets.SupportedObjects{Stops: true}}, &ctdf.DataSourceReference{DatasetID: "fixture"})
		require.NoError(t, err)
		read := func(id string) rawGTFSStop {
			var row rawGTFSStop
			require.NoError(t, db.Collection("stops_raw").FindOne(t.Context(), bson.M{"primaryidentifier": "fixture-stop-" + id}).Decode(&row))
			return row
		}
		a, parent := read("a"), read("p")
		require.Equal(t, []ctdf.TransportType{ctdf.TransportTypeBus}, a.TransportTypes)
		require.Equal(t, []string{"12"}, a.LinkServices)
		require.Empty(t, a.Bearing)
		require.Equal(t, name, a.PrimaryName)
		if fields == ",," {
			require.Equal(t, created, a.CreationDateTime)
			require.Empty(t, a.PlatformCode)
			require.Empty(t, a.Descriptor)
			require.Empty(t, a.LinkParentName)
			require.Empty(t, a.Associations)
			require.Empty(t, parent.TransportTypes)
		} else {
			require.False(t, a.CreationDateTime.IsZero())
			_, err := db.Collection("stops_raw").UpdateOne(t.Context(), bson.M{"primaryidentifier": a.PrimaryIdentifier}, bson.M{"$set": bson.M{"creationdatetime": created}})
			require.NoError(t, err)
			require.Equal(t, "A", a.PlatformCode)
			require.Equal(t, "N-bound", a.Descriptor)
			require.Equal(t, "Central Station", a.LinkParentName)
			require.Equal(t, a.TransportTypes, parent.TransportTypes)
		}
	}
}
