package manager

import (
	"testing"
	"time"
)

func TestSelectLuxembourgGTFSURLUsesLatestOfficialPrimaryZIP(t *testing.T) {
	older := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	newer := older.Add(7 * 24 * time.Hour)
	expected := "https://download.data.public.lu/resources/new/gtfs-current.zip"
	items := []luxembourgResource{
		{Title: "gtfs-current.zip", URL: expected, Type: "main", Format: "ZIP", Created: newer},
		{Title: "gtfs-old.zip", URL: "https://download.data.public.lu/resources/old/gtfs-old.zip", Type: "main", Format: "zip", Created: older},
		{Title: "gtfs-new.zip", URL: "https://example.org/gtfs-new.zip", Type: "main", Format: "zip", Created: newer.Add(time.Hour)},
		{Title: "gtfs-other.zip", URL: "https://download.data.public.lu/resources/gtfs-other.zip", Type: "community", Format: "zip", Created: newer.Add(time.Hour)},
	}
	got, err := selectLuxembourgGTFSURL(items, "gtfs-")
	if err != nil || got != expected {
		t.Fatalf("selected %q, %v; want %q", got, err, expected)
	}
	if _, err := selectLuxembourgGTFSURL(items[2:], "gtfs-"); err == nil {
		t.Fatal("accepted a list with no eligible publisher ZIP")
	}
}
