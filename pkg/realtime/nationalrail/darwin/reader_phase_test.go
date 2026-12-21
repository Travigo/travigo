package darwin

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReaderPhaseKeepsOldDarwinWriterLimit(t *testing.T) {
	b, e := encodeDarwinIdentityPayload(darwinWorkingIdentity{RID: strings.Repeat("x", 16<<10)}, true)
	if e != nil || !json.Valid(b) {
		t.Fatalf("phase-one identity format changed %v", e)
	}
}
