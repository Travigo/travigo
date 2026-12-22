package departuregraph

import (
	"encoding/gob"
	"fmt"
	"io"
	"reflect"
)

const snapshotChunkEntries = 4096

func snapshotUsesField(version int, name string) bool {
	if version < 12 && (name == "PatternIndexes8" || name == "PatternIndexes16") {
		return false
	}
	if name == "DatasetVersions" && version < 11 {
		return false
	}
	if version >= 10 {
		switch name {
		case "Strings", "Paths", "JourneyDays", "DayJourneys", "Departures", "ArrivalJourneyOffsets", "ArrivalJourneys":
			return false
		default:
			return true
		}
	}
	switch name {
	case "StringData", "StringOffsets", "PathTemplates", "PathTimes", "DayJourneyBits", "DepartureBuckets", "FlatDepartures":
		return false
	default:
		return true
	}
}

// v9/v10 keep each gob message small, including slices stored inside maps.
// Hot large collections are encoded/decoded with typed loops to avoid reflect
// interface boxing per element or bucket.
func encodeSnapshot(w io.Writer, snapshot snapshotFile) error {
	encoder := gob.NewEncoder(w)
	header := snapshot
	fields := reflect.ValueOf(&header).Elem()
	for i := 0; i < fields.NumField(); i++ {
		if kind := fields.Field(i).Kind(); kind == reflect.Slice || kind == reflect.Map {
			fields.Field(i).SetZero()
		}
	}
	if err := encoder.Encode(header); err != nil {
		return err
	}
	fields = reflect.ValueOf(snapshot)
	for i := 0; i < fields.NumField(); i++ {
		name := fields.Type().Field(i).Name
		field := fields.Field(i)
		if field.Kind() != reflect.Slice && field.Kind() != reflect.Map {
			continue
		}
		if !snapshotUsesField(snapshot.Version, name) {
			continue
		}
		if err := encoder.Encode(name); err != nil {
			return err
		}
		if err := encodeSnapshotNamedField(encoder, name, &snapshot, field); err != nil {
			return err
		}
	}
	return encoder.Encode("")
}

func encodeSliceChunks[T any](encoder *gob.Encoder, values []T) error {
	if values == nil {
		return encoder.Encode(-1)
	}
	length := len(values)
	if err := encoder.Encode(length); err != nil {
		return err
	}
	const byteChunkSize = 1024 * 1024
	if _, ok := any(values).([]byte); ok {
		raw := any(values).([]byte)
		for start := 0; start < length; start += byteChunkSize {
			if err := encoder.Encode(raw[start:min(start+byteChunkSize, length)]); err != nil {
				return err
			}
		}
		return nil
	}
	for start := 0; start < length; start += snapshotChunkEntries {
		if err := encoder.Encode(values[start:min(start+snapshotChunkEntries, length)]); err != nil {
			return err
		}
	}
	return nil
}

func decodeSliceChunks[T any](decoder *gob.Decoder) ([]T, error) {
	var length int
	if err := decoder.Decode(&length); err != nil {
		return nil, err
	}
	if length < -1 {
		return nil, fmt.Errorf("invalid collection length %d", length)
	}
	if length == -1 {
		return nil, nil
	}
	out := make([]T, length)
	chunkSize := snapshotChunkEntries
	if _, ok := any(out).([]byte); ok {
		chunkSize = 1024 * 1024
	}
	for start := 0; start < length; start += chunkSize {
		count := min(chunkSize, length-start)
		chunk := out[start : start+count]
		if err := decoder.Decode(&chunk); err != nil {
			return nil, err
		}
		if len(chunk) != count {
			return nil, fmt.Errorf("invalid snapshot chunk length")
		}
		// gob.Decode into a pre-sliced slice may reallocate if cap differs; copy if needed.
		if &chunk[0] != &out[start] {
			copy(out[start:start+count], chunk)
		}
	}
	return out, nil
}

func encodeSnapshotNamedField(encoder *gob.Encoder, name string, s *snapshotFile, field reflect.Value) error {
	switch name {
	case "StringData":
		return encodeSliceChunks(encoder, s.StringData)
	case "StringOffsets":
		return encodeSliceChunks(encoder, s.StringOffsets)
	case "PathTemplates":
		return encodeSliceChunks(encoder, s.PathTemplates)
	case "PathTimes":
		return encodeSliceChunks(encoder, s.PathTimes)
	case "Paths":
		return encodeSliceChunks(encoder, s.Paths)
	case "Journeys":
		return encodeSliceChunks(encoder, s.Journeys)
	case "FlatDepartures":
		return encodeSliceChunks(encoder, s.FlatDepartures)
	case "PatternDepartureGroups":
		return encodeSliceChunks(encoder, s.PatternDepartureGroups)
	case "PatternIndexes8":
		return encodeSliceChunks(encoder, s.PatternIndexes8)
	case "PatternIndexes16":
		return encodeSliceChunks(encoder, s.PatternIndexes16)
	case "PatternDepartureIndexes":
		return encodeSliceChunks(encoder, s.PatternDepartureIndexes)
	case "ArrivalPatterns":
		return encodeSliceChunks(encoder, s.ArrivalPatterns)
	case "StaticPatterns":
		return encodeSliceChunks(encoder, s.StaticPatterns)
	case "StaticPatternStops":
		return encodeSliceChunks(encoder, s.StaticPatternStops)
	case "JourneyPatterns":
		return encodeSliceChunks(encoder, s.JourneyPatterns)
	case "Replacements":
		return encodeSliceChunks(encoder, s.Replacements)
	case "Transfers":
		return encodeSliceChunks(encoder, s.Transfers)
	case "ReverseTransferOrigins":
		return encodeSliceChunks(encoder, s.ReverseTransferOrigins)
	case "StopIdentifiers":
		return encodeSliceChunks(encoder, s.StopIdentifiers)
	case "Stops":
		return encodeSliceChunks(encoder, s.Stops)
	case "StopAliases":
		return encodeSliceChunks(encoder, s.StopAliases)
	case "DepartureBuckets":
		if s.DepartureBuckets == nil {
			return encoder.Encode(-1)
		}
		if err := encoder.Encode(len(s.DepartureBuckets)); err != nil {
			return err
		}
		for k, v := range s.DepartureBuckets {
			if err := encoder.Encode(k); err != nil {
				return err
			}
			if err := encoder.Encode(v); err != nil {
				return err
			}
		}
		return nil
	case "Boardings":
		if s.Boardings == nil {
			return encoder.Encode(-1)
		}
		if err := encoder.Encode(len(s.Boardings)); err != nil {
			return err
		}
		for k, v := range s.Boardings {
			if err := encoder.Encode(k); err != nil {
				return err
			}
			if err := encodeSliceChunks(encoder, v); err != nil {
				return err
			}
		}
		return nil
	case "CompleteStops":
		if s.CompleteStops == nil {
			return encoder.Encode(-1)
		}
		if err := encoder.Encode(len(s.CompleteStops)); err != nil {
			return err
		}
		for k, v := range s.CompleteStops {
			if err := encoder.Encode(k); err != nil {
				return err
			}
			if err := encoder.Encode(v); err != nil {
				return err
			}
		}
		return nil
	default:
		return encodeSnapshotCollection(encoder, field)
	}
}

func decodeSnapshotNamedField(decoder *gob.Decoder, name string, s *snapshotFile, field reflect.Value) error {
	var err error
	switch name {
	case "StringData":
		s.StringData, err = decodeSliceChunks[byte](decoder)
		return err
	case "StringOffsets":
		s.StringOffsets, err = decodeSliceChunks[uint32](decoder)
		return err
	case "PathTemplates":
		s.PathTemplates, err = decodeSliceChunks[pathTemplateRecord](decoder)
		return err
	case "PathTimes":
		s.PathTimes, err = decodeSliceChunks[pathTimeRecord](decoder)
		return err
	case "Paths":
		s.Paths, err = decodeSliceChunks[pathRecord](decoder)
		return err
	case "Journeys":
		s.Journeys, err = decodeSliceChunks[journeyRecord](decoder)
		return err
	case "FlatDepartures":
		s.FlatDepartures, err = decodeSliceChunks[departureEntry](decoder)
		return err
	case "PatternDepartureGroups":
		s.PatternDepartureGroups, err = decodeSliceChunks[patternDepartureGroup](decoder)
		return err
	case "PatternIndexes8":
		s.PatternIndexes8, err = decodeSliceChunks[uint8](decoder)
		return err
	case "PatternIndexes16":
		s.PatternIndexes16, err = decodeSliceChunks[uint16](decoder)
		return err
	case "PatternDepartureIndexes":
		s.PatternDepartureIndexes, err = decodeSliceChunks[uint32](decoder)
		return err
	case "ArrivalPatterns":
		s.ArrivalPatterns, err = decodeSliceChunks[uint64](decoder)
		return err
	case "StaticPatterns":
		s.StaticPatterns, err = decodeSliceChunks[staticPatternRecord](decoder)
		return err
	case "StaticPatternStops":
		s.StaticPatternStops, err = decodeSliceChunks[uint32](decoder)
		return err
	case "JourneyPatterns":
		s.JourneyPatterns, err = decodeSliceChunks[uint32](decoder)
		return err
	case "Replacements":
		s.Replacements, err = decodeSliceChunks[stringID](decoder)
		return err
	case "Transfers":
		s.Transfers, err = decodeSliceChunks[transferRecord](decoder)
		return err
	case "ReverseTransferOrigins":
		s.ReverseTransferOrigins, err = decodeSliceChunks[uint32](decoder)
		return err
	case "StopIdentifiers":
		s.StopIdentifiers, err = decodeSliceChunks[stopIdentifierRecord](decoder)
		return err
	case "Stops":
		s.Stops, err = decodeSliceChunks[stopRecord](decoder)
		return err
	case "StopAliases":
		s.StopAliases, err = decodeSliceChunks[stringID](decoder)
		return err
	case "DepartureBuckets":
		var length int
		if err := decoder.Decode(&length); err != nil {
			return err
		}
		if length < -1 {
			return fmt.Errorf("invalid collection length %d", length)
		}
		if length == -1 {
			s.DepartureBuckets = nil
			return nil
		}
		m := make(map[bucketKey]departureBucket, length)
		for i := 0; i < length; i++ {
			var k bucketKey
			var v departureBucket
			if err := decoder.Decode(&k); err != nil {
				return err
			}
			if err := decoder.Decode(&v); err != nil {
				return err
			}
			m[k] = v
		}
		s.DepartureBuckets = m
		return nil
	case "Boardings":
		var length int
		if err := decoder.Decode(&length); err != nil {
			return err
		}
		if length < -1 {
			return fmt.Errorf("invalid collection length %d", length)
		}
		if length == -1 {
			s.Boardings = nil
			return nil
		}
		m := make(map[bucketKey][]departureEntry, length)
		for i := 0; i < length; i++ {
			var k bucketKey
			if err := decoder.Decode(&k); err != nil {
				return err
			}
			v, err := decodeSliceChunks[departureEntry](decoder)
			if err != nil {
				return err
			}
			m[k] = v
		}
		s.Boardings = m
		return nil
	case "CompleteStops":
		var length int
		if err := decoder.Decode(&length); err != nil {
			return err
		}
		if length < -1 {
			return fmt.Errorf("invalid collection length %d", length)
		}
		if length == -1 {
			s.CompleteStops = nil
			return nil
		}
		m := make(map[bucketKey]bool, length)
		for i := 0; i < length; i++ {
			var k bucketKey
			var v bool
			if err := decoder.Decode(&k); err != nil {
				return err
			}
			if err := decoder.Decode(&v); err != nil {
				return err
			}
			m[k] = v
		}
		s.CompleteStops = m
		return nil
	default:
		return decodeSnapshotCollection(decoder, field)
	}
}

func encodeSnapshotCollection(encoder *gob.Encoder, value reflect.Value) error {
	length := value.Len()
	if value.IsNil() {
		length = -1
	}
	if err := encoder.Encode(length); err != nil || length < 0 {
		return err
	}
	if value.Kind() == reflect.Slice {
		for start := 0; start < length; start += snapshotChunkEntries {
			if err := encoder.Encode(value.Slice(start, min(start+snapshotChunkEntries, length)).Interface()); err != nil {
				return err
			}
		}
		return nil
	}
	iterator := value.MapRange()
	for iterator.Next() {
		if err := encoder.Encode(iterator.Key().Interface()); err != nil {
			return err
		}
		entry := iterator.Value()
		if entry.Kind() == reflect.Slice {
			if err := encodeSnapshotCollection(encoder, entry); err != nil {
				return err
			}
		} else if err := encoder.Encode(entry.Interface()); err != nil {
			return err
		}
	}
	return nil
}

func decodeSnapshot(r io.Reader, snapshot *snapshotFile) error {
	decoder := gob.NewDecoder(r)
	if err := decoder.Decode(snapshot); err != nil {
		return err
	}
	if snapshot.Version < 1 || snapshot.Version > snapshotVersion {
		return fmt.Errorf("unsupported departure graph snapshot version %d", snapshot.Version)
	}
	if snapshot.Version < 9 {
		return nil
	}
	fields := reflect.ValueOf(snapshot).Elem()
	seen := map[string]bool{}
	for {
		var name string
		if err := decoder.Decode(&name); err != nil {
			return err
		}
		if name == "" {
			// Every collection used by this format version, including empty ones, is
			// required so a truncated checkpoint cannot masquerade as complete.
			for i := 0; i < fields.NumField(); i++ {
				fieldName := fields.Type().Field(i).Name
				if kind := fields.Field(i).Kind(); (kind == reflect.Slice || kind == reflect.Map) && snapshotUsesField(snapshot.Version, fieldName) && !seen[fieldName] {
					return fmt.Errorf("missing snapshot field %s", fieldName)
				}
			}
			return nil
		}
		field := fields.FieldByName(name)
		if !field.IsValid() || (field.Kind() != reflect.Slice && field.Kind() != reflect.Map) || !snapshotUsesField(snapshot.Version, name) || seen[name] {
			return fmt.Errorf("invalid snapshot field %q", name)
		}
		seen[name] = true
		if err := decodeSnapshotNamedField(decoder, name, snapshot, field); err != nil {
			return fmt.Errorf("decode snapshot %s: %w", name, err)
		}
	}
}

func decodeSnapshotCollection(decoder *gob.Decoder, value reflect.Value) error {
	var length int
	if err := decoder.Decode(&length); err != nil {
		return err
	}
	if length < -1 {
		return fmt.Errorf("invalid collection length %d", length)
	}
	if length == -1 {
		value.SetZero()
		return nil
	}
	if value.Kind() == reflect.Slice {
		value.Set(reflect.MakeSlice(value.Type(), length, length))
		chunk := reflect.New(value.Type())
		for start := 0; start < length; start += snapshotChunkEntries {
			count := min(snapshotChunkEntries, length-start)
			chunk.Elem().Set(value.Slice(start, start+count))
			if err := decoder.DecodeValue(chunk); err != nil {
				return err
			}
			if chunk.Elem().Len() != count {
				return fmt.Errorf("invalid snapshot chunk length")
			}
		}
		return nil
	}
	value.Set(reflect.MakeMapWithSize(value.Type(), length))
	key, entry := reflect.New(value.Type().Key()), reflect.New(value.Type().Elem())
	for i := 0; i < length; i++ {
		// Gob omits zero struct fields; do not carry them over from the
		// preceding bucket/grid key when reusing the decode destination.
		key.Elem().SetZero()
		if err := decoder.DecodeValue(key); err != nil {
			return err
		}
		entry.Elem().SetZero()
		if entry.Elem().Kind() == reflect.Slice {
			if err := decodeSnapshotCollection(decoder, entry.Elem()); err != nil {
				return err
			}
		} else if err := decoder.DecodeValue(entry); err != nil {
			return err
		}
		value.SetMapIndex(key.Elem(), entry.Elem())
	}
	return nil
}
