package railutils

import (
	"os"
	"testing"
)

// The hydrated fixture came from the full MessagePack writer.
func TestForwardHydratedStopWriterFixture(t *testing.T) {
	b, err := os.ReadFile("testdata/rollout-stop-v2.msgp")
	if err != nil {
		t.Fatal(err)
	}
	s := decodeRailStopCache(string(b))
	if s == nil || len(s.Services) != 2 || s.Services[0] != nil || s.Services[1] == nil || s.Services[1].PrimaryIdentifier != "service42" {
		t.Fatalf("lost hydrated services: %#v", s)
	}
}
