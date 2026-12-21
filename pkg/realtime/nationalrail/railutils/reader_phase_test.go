package railutils

import (
	"encoding/json"
	"github.com/travigo/travigo/pkg/ctdf"
	"testing"
)

func TestReaderPhaseKeepsOldHydratedStopWriter(t *testing.T) {
	s := fixtureRailStop()
	s.Services = []*ctdf.Service{{PrimaryIdentifier: "x"}}
	if !json.Valid([]byte(encodeRailStopCache(s, true))) {
		t.Fatal("phase-one writer emitted hydrated stop binary")
	}
}
