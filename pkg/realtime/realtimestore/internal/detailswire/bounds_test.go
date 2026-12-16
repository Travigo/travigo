package detailswire

import (
	"github.com/tinylib/msgp/msgp"
	"testing"
)

func TestDecodeRejectsHugeNestedCollectionHeader(t *testing.T) {
	b := msgp.AppendArrayHeader(nil, 3)
	b = msgp.AppendString(b, "Point")
	b = msgp.AppendArrayHeader(b, ^uint32(0))
	var l Location
	if _, err := l.UnmarshalMsg(b); err == nil || l.Coordinates != nil {
		t.Fatalf("unbounded decode attempted: %v", err)
	}
	l.Coordinates = make([]float64, maxCollectionEntries+1)
	if _, err := l.MarshalMsg(nil); err == nil {
		t.Fatal("encoded collection the decoder would reject")
	}
}
