package gtfs

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"io"
	"strings"
)

// gtfsTextQuoteReader repairs literal quotes in unquoted display text fields.
// Identifiers, times and other structured fields remain subject to strict CSV
// parsing. Quoted fields, including multiline fields, pass through unchanged.
type gtfsTextQuoteReader struct {
	source  *bufio.Reader
	pending []byte
	text    []bool
	quoted  bool
	column  int
	err     error
}

func newGTFSTextQuoteReader(source io.Reader) *gtfsTextQuoteReader {
	return &gtfsTextQuoteReader{source: bufio.NewReader(source)}
}

func (r *gtfsTextQuoteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		line, err := r.source.ReadBytes('\n')
		r.err = err
		if len(line) == 0 {
			continue
		}
		r.pending = r.repair(line)
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *gtfsTextQuoteReader) repair(line []byte) []byte {
	// Comments are skipped by encoding/csv and must not affect quote state.
	if !r.quoted && len(line) > 0 && line[0] == '#' {
		return line
	}
	if r.text == nil {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] == '#' {
			return line
		}
		reader := csv.NewReader(bytes.NewReader(line))
		reader.TrimLeadingSpace = true
		header, err := reader.Read()
		if err == nil {
			r.text = make([]bool, len(header))
			for i, name := range header {
				switch strings.TrimSpace(name) {
				case "agency_name", "stop_name", "stop_desc", "route_short_name",
					"route_long_name", "route_desc", "trip_headsign", "trip_short_name",
					"stop_headsign":
					r.text[i] = true
				}
			}
		}
		return line
	}
	if !r.quoted && !bytes.ContainsRune(line, '"') {
		r.column = 0
		return line
	}

	var out []byte
	copied := 0
	for i := 0; i < len(line); {
		if r.quoted {
			if line[i] == '"' {
				if i+1 < len(line) && line[i+1] == '"' {
					i += 2
					continue
				}
				r.quoted = false
			}
			i++
			continue
		}
		switch line[i] {
		case ',':
			r.column++
			i++
			continue
		case '\r', '\n':
			r.column = 0
			i++
			continue
		}
		start := i
		// Match encoding/csv's TrimLeadingSpace for ordinary ASCII spaces.
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		// Some exports double both enclosing quotes, producing ""Name"".
		// Accept this only for display text with an unambiguous single-line value.
		if r.column < len(r.text) && r.text[r.column] && i+2 < len(line) && line[i] == '"' && line[i+1] == '"' {
			end := i + 2
			for end < len(line) && line[end] != '"' && line[end] != ',' && line[end] != '\r' && line[end] != '\n' {
				end++
			}
			if end > i+2 && end+1 < len(line) && line[end] == '"' && line[end+1] == '"' &&
				(end+2 == len(line) || line[end+2] == ',' || line[end+2] == '\r' || line[end+2] == '\n') {
				out = append(out, line[copied:i]...)
				out = append(out, line[i+1:end+1]...)
				i = end + 2
				copied = i
				continue
			}
		}
		if i < len(line) && line[i] == '"' {
			r.quoted = true
			i++
			continue
		}
		bareQuote := false
		for i < len(line) && line[i] != ',' && line[i] != '\r' && line[i] != '\n' {
			bareQuote = bareQuote || line[i] == '"'
			i++
		}
		if bareQuote && r.column < len(r.text) && r.text[r.column] {
			out = append(out, line[copied:start]...)
			out = append(out, '"')
			out = append(out, bytes.ReplaceAll(line[start:i], []byte{'"'}, []byte{'"', '"'})...)
			out = append(out, '"')
			copied = i
		}
	}
	if copied == 0 {
		return line
	}
	return append(out, line[copied:]...)
}
