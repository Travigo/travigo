package gtfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRepairATDQuotes(t *testing.T) {
	const name = `Kultūras centrs "Ulbrokas Pērle"`
	files := make(map[string]string)
	for file, data := range map[string]string{
		"stops.txt": "stop_id, stop_code, stop_name, stop_lat, stop_lon\r\n" +
			"8972, 4752, \"" + name + "\", 56.94, 24.28\r\n" +
			"8973, 4752, \"A, \"\"B\"\"\", 56.95, 24.29\r\n",
		"stop_times.txt": "trip_id, arrival_time, departure_time, stop_id, stop_sequence, stop_headsign, pickup_type\n" +
			"269306, 09:18:00, 09:18:00, 8972, 24, \"" + name + "\", 1\n",
	} {
		files[file] = filepath.Join(t.TempDir(), file)
		if err := os.WriteFile(files[file], []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := repairATDQuotes(files); err != nil {
		t.Fatal(err)
	}
	var stops []Stop
	if err := readGTFSRows(files["stops.txt"], "stops.txt", func(s Stop) error {
		stops = append(stops, s)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(stops) != 2 || stops[0].Name != name || stops[0].Longitude != 24.28 || stops[1].Name != `A, "B"` {
		t.Fatalf("unexpected stops: %+v", stops)
	}
	var call StopTime
	if err := readGTFSRows(files["stop_times.txt"], "stop_times.txt", func(s StopTime) error {
		call = s
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if call.StopHeadsign != name || call.StopSequence != 24 || call.PickupType != 1 {
		t.Fatalf("unexpected call: %+v", call)
	}
}
