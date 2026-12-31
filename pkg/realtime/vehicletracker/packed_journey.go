package vehicletracker

import (
	"fmt"
	"reflect"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsoncodec"
	"go.mongodb.org/mongo-driver/bson/bsonrw"
	"go.mongodb.org/mongo-driver/bson/bsontype"
	"go.mongodb.org/mongo-driver/x/bsonx/bsoncore"
)

// MongoDB misses lack the call count kept by the compact cache. Walk only
// the array element lengths before allocating the final slice. Leave legacy
// shapes and conversions to the standard driver.
func decodeTrackedJourney(raw bson.Raw, journey *ctdf.Journey) error {
	calls, ok := raw.Lookup("calls").ArrayOK()
	if !ok || len(calls) <= 5 || calls[len(calls)-1] != 0 {
		return bson.Unmarshal(raw, journey)
	}
	count := 0
	for rest := calls[4 : len(calls)-1]; len(rest) > 0; count++ {
		if bsontype.Type(rest[0]) != bsontype.EmbeddedDocument {
			return bson.Unmarshal(raw, journey)
		}
		element, next, ok := bsoncore.ReadElement(rest)
		// Type, index digit, terminator and at least a five-byte document.
		if !ok || len(element) < 8 {
			return bson.Unmarshal(raw, journey)
		}
		rest = next
	}
	return decodePackedJourney(raw, count, journey)
}

// Decode directly into the final allocation. Avoid boxing each time and
// string in a reflect.Value for the common BSON types. The driver's codecs
// still handle other representations, including dates encoded as strings.
var packedJourneyRegistry = func() *bsoncodec.Registry {
	registry := bson.NewRegistry()
	registry.RegisterTypeDecoder(reflect.TypeFor[[]ctdf.JourneyCall](), bsoncodec.ValueDecoderFunc(decodePackedCalls))
	registry.RegisterTypeDecoder(reflect.TypeFor[ctdf.ServiceTime](), bsoncodec.ValueDecoderFunc(func(dc bsoncodec.DecodeContext, r bsonrw.ValueReader, dst reflect.Value) error {
		if r.Type() != bsontype.DateTime {
			return bsoncodec.DefaultValueDecoders{}.ValueUnmarshalerDecodeValue(dc, r, dst)
		}
		ms, err := r.ReadDateTime()
		if err == nil {
			*dst.Addr().Interface().(*ctdf.ServiceTime) = ctdf.ServiceTimeFromLegacy(time.UnixMilli(ms).UTC())
		}
		return err
	}))
	stringCodec := bsoncodec.NewStringCodec()
	registry.RegisterTypeDecoder(reflect.TypeFor[string](), bsoncodec.ValueDecoderFunc(func(dc bsoncodec.DecodeContext, r bsonrw.ValueReader, dst reflect.Value) error {
		if r.Type() != bsontype.String {
			return stringCodec.DecodeValue(dc, r, dst)
		}
		value, err := r.ReadString()
		if err == nil {
			dst.SetString(value)
		}
		return err
	}))
	return registry
}()

func decodePackedJourney(raw bson.Raw, count int, journey *ctdf.Journey) error {
	journey.Calls = make([]ctdf.JourneyCall, count)
	decoder, err := bson.NewDecoder(bsonrw.NewBSONDocumentReader(raw))
	if err != nil {
		return err
	}
	if err = decoder.SetRegistry(packedJourneyRegistry); err != nil {
		return err
	}
	return decoder.Decode(journey)
}

func decodePackedCalls(dc bsoncodec.DecodeContext, reader bsonrw.ValueReader, dst reflect.Value) error {
	array, err := reader.ReadArray()
	if err != nil {
		return err
	}
	codec, err := dc.LookupDecoder(dst.Type().Elem())
	if err != nil {
		return err
	}
	for i := 0; i < dst.Len(); i++ {
		value, err := array.ReadValue()
		if err != nil {
			return fmt.Errorf("read cached call %d: %w", i, err)
		}
		if err = codec.DecodeValue(dc, value, dst.Index(i)); err != nil {
			return fmt.Errorf("decode cached call %d: %w", i, err)
		}
	}
	if _, err = array.ReadValue(); err != bsonrw.ErrEOA {
		return fmt.Errorf("cached journey exceeds %d calls", dst.Len())
	}
	return nil
}
