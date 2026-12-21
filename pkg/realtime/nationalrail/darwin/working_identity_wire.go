package darwin

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/travigo/travigo/pkg/realtime/internal/cachewire"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
)

const darwinIdentityFamily = "TVRI"
const darwinIdentityHeader = darwinIdentityFamily + "\x01"
const maxDarwinIdentityBytes = 16 << 10

func encodeDarwinIdentityPayload(identity darwinWorkingIdentity, binary bool) ([]byte, error) {
	// If any string requires JSON's legacy invalid-UTF-8 substitution or
	// the payload is unexpectedly large, keep the original writer.
	if binary && utf8.ValidString(identity.Ref) && utf8.ValidString(identity.Date) &&
		utf8.ValidString(identity.RID) && utf8.ValidString(identity.UID) {
		wire := cachewire.DarwinIdentity{Ref: identity.Ref, Date: identity.Date, RID: identity.RID, UID: identity.UID}
		if wire.Msgsize()+len(darwinIdentityHeader) <= maxDarwinIdentityBytes {
			return wire.MarshalMsg([]byte(darwinIdentityHeader))
		}
	}
	return json.Marshal(identity)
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
