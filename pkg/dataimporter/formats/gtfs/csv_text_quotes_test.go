package gtfs

import (
	"encoding/csv"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGTFSTextQuoteReader(t *testing.T) {
	tests := []struct {
		name  string
		input string
		rows  [][]string
	}{
		{
			name:  "comments do not affect quoted state",
			input: "stop_id,stop_name\n# ignored \"comment\na,Name \"East\"\n",
			rows:  [][]string{{"stop_id", "stop_name"}, {"a", "Name \"East\""}},
		},
		{
			name:  "bare display quotes",
			input: "stop_id,stop_name,stop_lat\na,Groblje \"Đurinci\",44\n",
			rows:  [][]string{{"stop_id", "stop_name", "stop_lat"}, {"a", "Groblje \"Đurinci\"", "44"}},
		},
		{
			name:  "valid quoted multiline fields",
			input: "stop_id,stop_name,stop_lat\na,\"A, B\nC \"\"D\"\"\",44\nb,Next,45\n",
			rows:  [][]string{{"stop_id", "stop_name", "stop_lat"}, {"a", "A, B\nC \"D\"", "44"}, {"b", "Next", "45"}},
		},
		{
			name:  "doubled display wrappers",
			input: "trip_id,trip_headsign,shape_id\na,\"\"CATALINA EXPRESS\"\",s\n",
			rows:  [][]string{{"trip_id", "trip_headsign", "shape_id"}, {"a", "CATALINA EXPRESS", "s"}},
		},
		{
			name:  "multiple display fields",
			input: "route_id,route_short_name,route_long_name\nr,C-01 \"B\",Road \"East\"\n",
			rows:  [][]string{{"route_id", "route_short_name", "route_long_name"}, {"r", "C-01 \"B\"", "Road \"East\""}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := csv.NewReader(newGTFSTextQuoteReader(strings.NewReader(tt.input)))
			reader.Comment = '#'
			rows, err := reader.ReadAll()
			require.NoError(t, err)
			require.Equal(t, tt.rows, rows)
		})
	}
}

func TestGTFSTextQuoteReaderKeepsIdentifiersStrict(t *testing.T) {
	reader := csv.NewReader(newGTFSTextQuoteReader(strings.NewReader("stop_id,stop_name\na\"b,Name\n")))
	_, err := reader.Read()
	require.NoError(t, err)
	_, err = reader.Read()
	require.ErrorIs(t, err, csv.ErrBareQuote)
}

func TestGTFSTextQuoteReaderPreservesFinalLine(t *testing.T) {
	data, err := io.ReadAll(newGTFSTextQuoteReader(strings.NewReader("stop_id,stop_name\na,Name \"East\"")))
	require.NoError(t, err)
	require.Equal(t, "stop_id,stop_name\na,\"Name \"\"East\"\"\"", string(data))
}

func TestGTFSCSVRepeatedDropOffType(t *testing.T) {
	type stopTime struct {
		Trip     string `csv:"trip_id"`
		Sequence string `csv:"stop_sequence"`
		DropOff  string `csv:"drop_off_type"`
	}
	for _, tt := range []struct {
		row   string
		valid bool
	}{
		{"a,1,3,3", true},
		{"a,1,3,2", false},
		{"a,1,9,9", false},
		{"a,1,3,3,3", false},
	} {
		decoder, err := newGTFSCSVDecoder[stopTime](strings.NewReader("trip_id,stop_sequence,drop_off_type\n" + tt.row + "\n"))
		require.NoError(t, err)
		row, err := decoder.Read()
		if tt.valid {
			require.NoError(t, err)
			require.Equal(t, "3", row.DropOff)
		} else {
			require.Error(t, err)
		}
	}
}
