package gtfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSortedStopTimeGroupsSortsAndGroupsUnorderedFile(t *testing.T) {
	stopTimesPath := filepath.Join(t.TempDir(), "stop_times.txt")
	err := os.WriteFile(stopTimesPath, []byte(`trip_id,arrival_time,departure_time,stop_id,stop_headsign,stop_sequence,pickup_type,drop_off_type
trip-b,09:05:00,09:05:30,stop-4,,2,0,0
trip-a,08:05:00,08:05:30,stop-2,,2,0,0
trip-b,09:00:00,09:00:30,stop-3,,1,0,0
trip-a,08:00:00,08:00:30,stop-1,,1,0,0
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	groups, err := newSortedStopTimeGroups(stopTimesPath)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()

	var gotTripIDs []string
	gotSequences := map[string][]int{}
	err = groups.Process(func(tripID string, stopTimes []StopTime) error {
		gotTripIDs = append(gotTripIDs, tripID)
		for _, stopTime := range stopTimes {
			gotSequences[tripID] = append(gotSequences[tripID], stopTime.StopSequence)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	assertStringsEqual(t, gotTripIDs, []string{"trip-a", "trip-b"})
	assertIntsEqual(t, gotSequences["trip-a"], []int{1, 2})
	assertIntsEqual(t, gotSequences["trip-b"], []int{1, 2})
}

func TestSortedStopTimeGroupsMergesTripsAcrossChunks(t *testing.T) {
	chunkA, err := writeSortedStopTimeChunk([]StopTime{
		{TripID: "trip-a", StopSequence: 2},
		{TripID: "trip-b", StopSequence: 1},
	})
	if err != nil {
		t.Fatal(err)
	}

	chunkB, err := writeSortedStopTimeChunk([]StopTime{
		{TripID: "trip-a", StopSequence: 1},
		{TripID: "trip-b", StopSequence: 2},
	})
	if err != nil {
		os.Remove(chunkA)
		t.Fatal(err)
	}

	groups := sortedStopTimeGroups{chunkFiles: []string{chunkA, chunkB}}
	defer groups.Close()

	gotSequences := map[string][]int{}
	err = groups.Process(func(tripID string, stopTimes []StopTime) error {
		for _, stopTime := range stopTimes {
			gotSequences[tripID] = append(gotSequences[tripID], stopTime.StopSequence)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	assertIntsEqual(t, gotSequences["trip-a"], []int{1, 2})
	assertIntsEqual(t, gotSequences["trip-b"], []int{1, 2})
}

func TestSortedStopTimeGroupsStripsUTF8BOMFromHeader(t *testing.T) {
	stopTimesPath := filepath.Join(t.TempDir(), "stop_times.txt")
	err := os.WriteFile(stopTimesPath, []byte("\ufefftrip_id,arrival_time,departure_time,stop_id,stop_sequence,pickup_type,drop_off_type\ntrip-a,08:00:00,08:00:30,stop-1,1,0,0\ntrip-a,08:05:00,08:05:30,stop-2,2,0,0\ntrip-b,09:00:00,09:00:30,stop-3,1,0,0\ntrip-b,09:05:00,09:05:30,stop-4,2,0,0\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	groups, err := newSortedStopTimeGroups(stopTimesPath)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()

	var gotTripIDs []string
	err = groups.Process(func(tripID string, stopTimes []StopTime) error {
		gotTripIDs = append(gotTripIDs, tripID)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	assertStringsEqual(t, gotTripIDs, []string{"trip-a", "trip-b"})
}

func TestSortedStopTimeGroupsStopsOnProcessorError(t *testing.T) {
	stopTimesPath := filepath.Join(t.TempDir(), "stop_times.txt")
	err := os.WriteFile(stopTimesPath, []byte(`trip_id,arrival_time,departure_time,stop_id,stop_headsign,stop_sequence,pickup_type,drop_off_type
trip-a,08:00:00,08:00:30,stop-1,,1,0,0
trip-a,08:05:00,08:05:30,stop-2,,2,0,0
trip-b,09:00:00,09:00:30,stop-3,,1,0,0
trip-b,09:05:00,09:05:30,stop-4,,2,0,0
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	groups, err := newSortedStopTimeGroups(stopTimesPath)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()

	var seenTripIDs []string
	err = groups.Process(func(tripID string, stopTimes []StopTime) error {
		seenTripIDs = append(seenTripIDs, tripID)
		if tripID == "trip-a" {
			return assert.AnError
		}
		return nil
	})
	assert.ErrorIs(t, err, assert.AnError)
	assertStringsEqual(t, seenTripIDs, []string{"trip-a"})
}

func TestSortedStopTimeGroupsHandlesNullPickupAndDropOff(t *testing.T) {
	stopTimesPath := filepath.Join(t.TempDir(), "stop_times.txt")
	err := os.WriteFile(stopTimesPath, []byte(`trip_id,arrival_time,departure_time,stop_id,stop_sequence,pickup_type,drop_off_type
trip-a,08:00:00,08:00:30,stop-1,1,null,1
trip-a,08:05:00,08:05:30,stop-2,2,1," NULL "
trip-a,08:10:00,08:10:30,stop-3,3,2,3
trip-a,08:15:00,08:15:30,stop-4,4,,
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := newSortedStopTimeGroups(stopTimesPath)
	if err != nil {
		t.Fatal(err)
	}
	defer groups.Close()
	var visits int
	err = groups.Process(func(tripID string, stopTimes []StopTime) error {
		visits++
		assert.Equal(t, "trip-a", tripID)
		var got [][2]int8
		for _, stopTime := range stopTimes {
			got = append(got, [2]int8{stopTime.PickupType, stopTime.DropOffType})
		}
		assert.Equal(t, [][2]int8{{0, 1}, {1, 0}, {2, 3}, {0, 0}}, got)
		return nil
	})
	assert.NoError(t, err)
	assert.Equal(t, 1, visits)
}

func TestSortedStopTimeGroupsStillRejectsInvalidNumbers(t *testing.T) {
	for _, tt := range []struct{ row, field string }{
		{"trip-a,stop-1,1,broken,0", "pickup_type"},
		{"trip-a,stop-1,1,0,broken", "drop_off_type"},
		{"trip-a,stop-1,null,0,0", "stop_sequence"},
	} {
		t.Run(tt.field, func(t *testing.T) {
			stopTimesPath := filepath.Join(t.TempDir(), "stop_times.txt")
			if err := os.WriteFile(stopTimesPath, []byte("trip_id,stop_id,stop_sequence,pickup_type,drop_off_type\n"+tt.row+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := newSortedStopTimeGroups(stopTimesPath)
			assert.ErrorContains(t, err, "line 2 field \""+tt.field+"\"")
		})
	}
}

func assertStringsEqual(t *testing.T, got []string, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func assertIntsEqual(t *testing.T, got []int, want []int) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestAdjustMyBasDwell(t *testing.T) {
	calls := []StopTime{
		{StopID: "A", ArrivalTime: "06:38:00", DepartureTime: "06:38:10"},
		{StopID: "B", ArrivalTime: "06:38:00", DepartureTime: "06:38:10"},
		{StopID: "C", ArrivalTime: "06:38:00", DepartureTime: "06:38:10"},
		{StopID: "D", ArrivalTime: "06:37:00", DepartureTime: "06:37:10"},
		{StopID: "E", ArrivalTime: "06:37:00", DepartureTime: "06:38:10"},
	}
	original := append([]StopTime(nil), calls...)
	adjustMyBasDwell(calls)
	for i, want := range original {
		if i == 1 || i == 2 {
			want.ArrivalTime = "06:38:10"
		}
		if calls[i] != want {
			t.Errorf("call %d = %+v, want %+v", i, calls[i], want)
		}
	}
}
