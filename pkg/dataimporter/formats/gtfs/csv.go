package gtfs

import (
	"bufio"
	stdcsv "encoding/csv"
	"fmt"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
)

// gtfsCSVDecoder uses encoding/csv so quoted commas and escaped quotes stay within their fields.
type gtfsCSVDecoder[T any] struct {
	reader *stdcsv.Reader
	header []string
	fields []gtfsCSVColumn
}

type gtfsCSVColumn struct {
	index       int
	nullAsEmpty bool
}

func newGTFSCSVDecoder[T any](source io.Reader) (*gtfsCSVDecoder[T], error) {
	reader := stdcsv.NewReader(newGTFSTextQuoteReader(source))
	reader.Comment = '#'
	reader.TrimLeadingSpace = true

	header, err := reader.Read()
	if err != nil {
		return nil, err
	}
	if len(header) == 0 {
		return nil, fmt.Errorf("GTFS CSV has an empty header")
	}
	for i := range header {
		header[i] = strings.TrimSpace(header[i])
	}
	// Some publishers omit trailing empty columns on individual records. Accept
	// those as empty values, while still rejecting extra columns below.
	reader.FieldsPerRecord = -1

	recordType := reflect.TypeOf((*T)(nil)).Elem()
	if recordType.Kind() != reflect.Struct {
		return nil, fmt.Errorf("GTFS CSV record type %s is not a struct", recordType)
	}

	fieldIndexes := make(map[string]gtfsCSVColumn, recordType.NumField())
	for i := 0; i < recordType.NumField(); i++ {
		field := recordType.Field(i)
		if !field.IsExported() {
			continue
		}
		tag, ok := field.Tag.Lookup("csv")
		if !ok || tag == "-" {
			continue
		}
		name, option, _ := strings.Cut(tag, ",")
		if name == "" {
			continue
		}
		if _, exists := fieldIndexes[name]; !exists {
			fieldIndexes[name] = gtfsCSVColumn{index: i, nullAsEmpty: option == "nullasempty"}
		}
	}

	fields := make([]gtfsCSVColumn, len(header))
	for i, name := range header {
		fields[i].index = -1
		if column, ok := fieldIndexes[name]; ok {
			fields[i] = column
		}
	}

	return &gtfsCSVDecoder[T]{reader: reader, header: header, fields: fields}, nil
}

func (decoder *gtfsCSVDecoder[T]) Read() (T, error) {
	values, err := decoder.reader.Read()
	if err != nil {
		var record T
		return record, err
	}
	record, err := decoder.decode(values, decoder.reader.FieldPos)
	if err != nil {
		return record, fmt.Errorf("%w: %w", ErrInvalidSchedule, err)
	}
	return record, nil
}

func (decoder *gtfsCSVDecoder[T]) decode(values []string, fieldPos func(int) (int, int)) (T, error) {
	var record T
	// Some stop_times exports repeat the final drop_off_type column. Accept
	// only an identical valid enum when the header identifies a stop time.
	if n := len(decoder.header); n >= 3 && len(values) == n+1 &&
		decoder.header[n-1] == "drop_off_type" && values[n-1] == values[n] &&
		(values[n] == "0" || values[n] == "1" || values[n] == "2" || values[n] == "3") {
		var trip, sequence bool
		for _, name := range decoder.header {
			trip = trip || name == "trip_id"
			sequence = sequence || name == "stop_sequence"
		}
		if trip && sequence {
			values = values[:n]
		}
	}
	if len(values) > len(decoder.fields) {
		if fieldPos != nil {
			line, _ := fieldPos(len(values) - 1)
			return record, fmt.Errorf("csv: line %d: got %d fields, expected at most %d", line, len(values), len(decoder.fields))
		}
		return record, fmt.Errorf("csv: got %d fields, expected at most %d", len(values), len(decoder.fields))
	}

	recordValue := reflect.ValueOf(&record).Elem()
	for i, value := range values {
		column := decoder.fields[i]
		if column.index < 0 {
			continue
		}
		value = strings.TrimSpace(value)
		// Some producers serialize missing optional enums as literal null.
		if column.nullAsEmpty && strings.EqualFold(value, "null") {
			continue
		}
		if err := setGTFSCSVField(recordValue.Field(column.index), value); err != nil {
			if fieldPos == nil {
				return record, fmt.Errorf("csv: field %q: %w", decoder.header[i], err)
			}
			line, _ := fieldPos(i)
			return record, fmt.Errorf("csv: line %d field %q: %w", line, decoder.header[i], err)
		}
	}

	return record, nil
}

func setGTFSCSVField(field reflect.Value, value string) error {
	if value == "" {
		return nil
	}

	switch field.Kind() {
	case reflect.String:
		field.SetString(value)
	case reflect.Bool:
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return err
		}
		field.SetBool(parsed)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		parsed, err := strconv.ParseInt(value, 10, field.Type().Bits())
		if err != nil {
			return err
		}
		field.SetInt(parsed)
	case reflect.Float32, reflect.Float64:
		parsed, err := strconv.ParseFloat(value, field.Type().Bits())
		if err != nil {
			return err
		}
		field.SetFloat(parsed)
	default:
		return fmt.Errorf("cannot decode GTFS CSV value into %s", field.Type())
	}
	return nil
}

func readGTFSRows[T any](filePath, fileName string, visit func(T) error) error {
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open GTFS %s: %w", fileName, err)
	}
	defer file.Close()

	// Check for UTF-8 BOM that messes up headers
	reader := bufio.NewReader(file)

	if bytes, _ := reader.Peek(3); len(bytes) == 3 &&
		bytes[0] == 0xEF &&
		bytes[1] == 0xBB &&
		bytes[2] == 0xBF {
		_, _ = reader.Discard(3)
	}

	decoder, err := newGTFSCSVDecoder[T](reader)
	if err != nil {
		return err
	}

	// Nagano uses literal quotes inside unquoted translation text. Keep
	// strict parsing for identifiers, timetable data and fare tables.
	if fileName == "translations.txt" {
		decoder.reader.LazyQuotes = true
	}

	for {
		v, err := decoder.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if err := visit(v); err != nil {
			return err
		}
	}
	return nil
}

// readGTFSRowsSkippingMalformedPhysicalLines is for optional geometry tables
// such as shapes.txt. Their records contain only scalar fields, so a malformed
// CSV row can be skipped without losing synchronization with later rows.
func readGTFSRowsSkippingMalformedPhysicalLines[T any](filePath, fileName string, visit func(T) error) error {
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open GTFS %s: %w", fileName, err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	lineNumber := 0
	header := ""
	for scanner.Scan() {
		lineNumber++
		line := scanner.Text()
		if lineNumber == 1 {
			line = strings.TrimPrefix(line, "\uFEFF")
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		header = line
		break
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read GTFS %s header: %w", fileName, err)
	}
	if header == "" {
		return fmt.Errorf("GTFS %s has no header", fileName)
	}
	decoder, err := newGTFSCSVDecoder[T](strings.NewReader(header))
	if err != nil {
		return fmt.Errorf("read GTFS %s header: %w", fileName, err)
	}

	var input strings.Reader
	buffered := bufio.NewReader(&input)
	for scanner.Scan() {
		lineNumber++
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Some feeds put whitespace after a quoted final field. That is outside
		// the CSV record, but encoding/csv rejects it after a closing quote.
		line = trimmed

		input.Reset(line)
		buffered.Reset(&input)
		recordReader := stdcsv.NewReader(buffered)
		recordReader.Comment = '#'
		recordReader.TrimLeadingSpace = true
		recordReader.FieldsPerRecord = -1
		values, err := recordReader.Read()
		if err != nil {
			log.Warn().Str("file", fileName).Int("line", lineNumber).Err(err).Msg("Skipping malformed GTFS row")
			continue
		}
		row, err := decoder.decode(values, nil)
		if err != nil {
			log.Warn().Str("file", fileName).Int("line", lineNumber).Err(err).Msg("Skipping malformed GTFS row")
			continue
		}
		if err := visit(row); err != nil {
			return fmt.Errorf("GTFS %s line %d: %w", fileName, lineNumber, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read GTFS %s: %w", fileName, err)
	}
	return nil
}
