package naptan

import (
	"strconv"
	"strings"

	"github.com/paulcager/osgridref"
)

type Location struct {
	GridType    string
	Easting     string
	Northing    string
	Longitude   float64 `xml:"-"`
	Latitude    float64 `xml:"-"`
	Translation *struct {
		GridType  string
		Easting   string
		Northing  string
		Longitude *float64
		Latitude  *float64
	}
}

func (l *Location) UpdateCoordinates() {
	// Missing XML elements must not turn a partial translation into a point
	// on the Greenwich meridian. Keep an explicitly supplied zero longitude.
	if tr := l.Translation; tr != nil {
		l.Translation = nil // Release the XML values before retaining the national inventory.
		if tr.Latitude != nil && tr.Longitude != nil && *tr.Latitude != 0 {
			l.Latitude, l.Longitude = *tr.Latitude, *tr.Longitude
			return
		}
		if tr.Easting != "" && tr.Northing != "" {
			l.Easting, l.Northing = tr.Easting, tr.Northing
			if tr.GridType != "" {
				l.GridType = tr.GridType
			}
		}
	}
	// DfT also supplies British National Grid coordinates without GridType.
	if l.Latitude != 0 || (l.GridType != "" && l.GridType != "UKOS") {
		return
	}
	e, errE := strconv.Atoi(strings.TrimSpace(l.Easting))
	n, errN := strconv.Atoi(strings.TrimSpace(l.Northing))
	if errE != nil || errN != nil || e <= 0 || n <= 0 || e > 700000 || n > 1300000 {
		return
	}
	grid := osgridref.OsGridRef{Easting: e, Northing: n}
	l.Latitude, l.Longitude = grid.ToLatLon()
}
