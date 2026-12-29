package vehicletracker

import (
	"reflect"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
)

func TestTrackedShapeMatchesDriver(t *testing.T) {
	for _, track := range []any{
		[]ctdf.Location{{Type: "Point", Coordinates: []float64{-1.123, 52}}, {Type: "Point", Coordinates: []float64{2, 51}}},
		[]ctdf.Location{{Type: "Point", Coordinates: []float64{1, 2, 3}}},
		[]ctdf.Location{{Type: "other", Coordinates: []float64{1, 2}}},
		bson.A{bson.M{"type": "Point", "coordinates": bson.A{1, 2}}},
		bson.A{}, nil, "invalid",
	} {
		raw, err := bson.Marshal(bson.M{"primaryidentifier": "route", "track": track, "creationdatetime": time.Now(), "datasource": bson.M{"datasetid": "feed"}})
		if err != nil {
			t.Fatal(err)
		}
		var want ctdf.JourneyTrack
		var got trackedShape
		wantErr := bson.Unmarshal(raw, &want)
		err = bson.Unmarshal(raw, &got)
		got.JourneyTrack.Track = got.Points.legacy
		if got.Points.pairs != nil {
			got.JourneyTrack.Track = make([]ctdf.Location, got.Points.len())
			for i := range got.JourneyTrack.Track {
				got.JourneyTrack.Track[i] = got.Points.at(i)
			}
		}
		if (err == nil) != (wantErr == nil) || err == nil && !reflect.DeepEqual(got.JourneyTrack, want) {
			t.Fatalf("track %v: got %+v (%v), want %+v (%v)", track, got, err, want, wantErr)
		}
		if got.Points.len() == 2 && (got.Points.pairs == nil || cap(got.Points.at(0).Coordinates) != 2) {
			t.Fatal("point can overwrite its neighbour")
		}
	}
}

func BenchmarkTrackDecode(b *testing.B) {
	track := ctdf.JourneyTrack{PrimaryIdentifier: "route", Track: make([]ctdf.Location, 256)}
	for i := range track.Track {
		track.Track[i] = ctdf.Location{Type: "Point", Coordinates: []float64{float64(i) / 100, 52}}
	}
	raw, err := bson.Marshal(track)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("Driver", func(b *testing.B) {
		for b.Loop() {
			var v ctdf.JourneyTrack
			if err := bson.Unmarshal(raw, &v); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Tracker", func(b *testing.B) {
		for b.Loop() {
			var v trackedShape
			if err := bson.Unmarshal(raw, &v); err != nil {
				b.Fatal(err)
			}
		}
	})
}
