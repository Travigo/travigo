package naptan

import (
	"bufio"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/rs/zerolog/log"
	"golang.org/x/net/html/charset"
)

func (n *NaPTAN) ParseFile(reader io.Reader) error {
	// Keep the station/platform relationships in memory until the import has
	// assembled station stops; never publish an incomplete document.
	*n = NaPTAN{
		StopPoints: make([]*StopPoint, 0, 450000),
		StopAreas:  make([]*StopArea, 0, 100000),
	}
	// The DfT XML endpoint emits a UTF-8 BOM before the XML declaration.
	buffered := bufio.NewReader(reader)
	if prefix, _ := buffered.Peek(3); string(prefix) == "\uFEFF" {
		_, _ = buffered.Discard(3)
	}
	d := xml.NewDecoder(buffered)
	d.CharsetReader = charset.NewReaderLabel
	var rootSeen, rootClosed bool
	depth := 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("decode NaPTAN XML: %w", err)
		}

		switch ty := tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				if rootSeen || ty.Name.Local != "NaPTAN" {
					return errors.New("expected a single NaPTAN root element")
				}
				rootSeen = true
				depth++
				for _, attr := range ty.Attr {
					switch attr.Name.Local {
					case "CreationDateTime":
						n.CreationDateTime = attr.Value
					case "ModificationDateTime":
						n.ModificationDateTime = attr.Value
					case "SchemaVersion":
						n.SchemaVersion = attr.Value
					}
				}
				if err := n.Validate(); err != nil {
					return err
				}
				continue
			}
			switch ty.Name.Local {
			case "StopPoint":
				var stopPoint StopPoint
				if err := d.DecodeElement(&stopPoint, &ty); err != nil {
					return fmt.Errorf("decode NaPTAN stop point: %w", err)
				}
				if stopPoint.Location == nil || stopPoint.Descriptor == nil || stopPoint.AtcoCode == "" {
					return fmt.Errorf("NaPTAN stop %q missing required location, descriptor or ATCO code", stopPoint.AtcoCode)
				}
				stopPoint.Location.UpdateCoordinates()
				n.StopPoints = append(n.StopPoints, &stopPoint)
			case "StopArea":
				var stopArea StopArea
				if err := d.DecodeElement(&stopArea, &ty); err != nil {
					return fmt.Errorf("decode NaPTAN stop area: %w", err)
				}
				if stopArea.StopAreaCode == "" {
					return errors.New("NaPTAN stop area missing code")
				}
				if stopArea.Location != nil {
					stopArea.Location.UpdateCoordinates()
				}
				n.StopAreas = append(n.StopAreas, &stopArea)
			default:
				depth++
			}
		case xml.EndElement:
			depth--
			if depth == 0 {
				rootClosed = true
			}
		case xml.CharData:
			if depth == 0 && strings.TrimSpace(string(ty)) != "" {
				return errors.New("unexpected text outside NaPTAN root element")
			}
		}
	}
	if !rootSeen || !rootClosed || depth != 0 {
		return errors.New("incomplete NaPTAN document")
	}
	if len(n.StopPoints) == 0 {
		return errors.New("empty NaPTAN stop inventory")
	}
	log.Info().Msg("Successfully parsed document")
	log.Info().Msgf(" - Last modified %s", n.ModificationDateTime)
	log.Info().Msgf(" - Contains %d stops", len(n.StopPoints))
	log.Info().Msgf(" - Contains %d stop areas", len(n.StopAreas))
	return nil
}
