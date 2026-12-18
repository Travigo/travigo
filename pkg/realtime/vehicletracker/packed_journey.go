package vehicletracker

import (
	"fmt"
	"reflect"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsoncodec"
	"go.mongodb.org/mongo-driver/bson/bsonrw"
)

// Only compact cache hits have an exact call count from a previous decode.
// Decode into that allocation directly, avoiding the driver's temporary
// reflect.Value slice and per-call struct copies. All fields still use
// the driver's usual codecs. Keep this registry local to cache restores.
var packedJourneyRegistry = func() *bsoncodec.Registry {
	registry := bson.NewRegistry()
	registry.RegisterTypeDecoder(reflect.TypeFor[[]ctdf.JourneyCall](), bsoncodec.ValueDecoderFunc(decodePackedCalls))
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
