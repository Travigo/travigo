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
	l.Coordinates = make([]float64, 65537)
	data, err := l.MarshalMsg(nil)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Location
	if rest, err := decoded.UnmarshalMsg(data); err != nil || len(rest) != 0 || len(decoded.Coordinates) != len(l.Coordinates) {
		t.Fatalf("large valid collection: %v", err)
	}
}
