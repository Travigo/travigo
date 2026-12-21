package darwin

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/travigo/travigo/pkg/realtime/internal/cachewire"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
)

const darwinIdentityFamily = "TVRI"
const darwinIdentityHeader = darwinIdentityFamily + "\x01"

func encodeDarwinIdentityPayload(id darwinWorkingIdentity) ([]byte, error) {
	w := cachewire.DarwinIdentity{Ref: cachewire.Text(id.Ref), Date: cachewire.Text(id.Date), RID: cachewire.Text(id.RID), UID: cachewire.Text(id.UID)}
	out, err := w.MarshalMsg([]byte(darwinIdentityHeader))
	if len(out) > cachewire.MaxPayloadBytes-len(darwinTimestampLayout) {
		return nil, fmt.Errorf("Darwin identity exceeds Redis string limit")
	}
	return out, err
}

func decodeDarwinIdentityPayload(raw string) (darwinWorkingIdentity, error) {
	if !strings.HasPrefix(raw, darwinIdentityFamily) {
		var identity darwinWorkingIdentity
		err := json.Unmarshal([]byte(raw), &identity)
		return identity, err
	}
	if !strings.HasPrefix(raw, darwinIdentityHeader) || len(raw) > cachewire.MaxPayloadBytes {
		return darwinWorkingIdentity{}, fmt.Errorf("unsupported cached Darwin identity")
	}
	var wire cachewire.DarwinIdentity
	rest, err := wire.UnmarshalMsg([]byte(raw[len(darwinIdentityHeader):]))
	if err != nil {
		return darwinWorkingIdentity{}, err
	}
	if len(rest) != 0 {
		return darwinWorkingIdentity{}, fmt.Errorf("trailing cached Darwin identity data")
	}
	return darwinWorkingIdentity{WorkingRun: realtimestore.WorkingRun{Ref: wire.Ref, Date: wire.Date}, RID: wire.RID, UID: wire.UID}, nil
}
