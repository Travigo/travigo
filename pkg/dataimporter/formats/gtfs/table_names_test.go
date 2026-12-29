package gtfs

import (
	"archive/zip"
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGTFSCSVTableNames(t *testing.T) {
	archive := func(names ...string) *bytes.Reader {
		var data bytes.Buffer
		w := zip.NewWriter(&data)
		for _, name := range names {
			_, err := w.Create(name)
			require.NoError(t, err)
		}
		require.NoError(t, w.Close())
		return bytes.NewReader(data.Bytes())
	}
	t.Run("csv tables", func(t *testing.T) {
		var schedule Schedule
		defer schedule.Close()
		require.NoError(t, schedule.ParseFile(archive("agency.csv", "stops.csv", "routes.csv", "trips.csv", "stop_times.csv")))
		require.NotEmpty(t, schedule.fileMap["stop_times.txt"])
	})
	t.Run("duplicate tables", func(t *testing.T) {
		var schedule Schedule
		defer schedule.Close()
		require.ErrorIs(t, schedule.ParseFile(archive("agency.csv", "agency.txt")), ErrInvalidSchedule)
	})
	require.Equal(t, "notes.csv", gtfsTableName("notes.csv"))
}
