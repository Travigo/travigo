package travelinenoc

import (
	"encoding/xml"
	"io"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/util"
	"golang.org/x/net/html/charset"
)

func (t *TravelineData) ParseFile(reader io.Reader) error {
	d := xml.NewDecoder(util.NewValidUTF8Reader(reader))
	d.CharsetReader = charset.NewReaderLabel
	var sawRoot bool
	for {
		tok, err := d.Token()
		if err == io.EOF {
			// EOF means we're done.
			break
		} else if err != nil {
			return err
		}

		switch ty := tok.(type) {
		case xml.StartElement:
			switch ty.Name.Local {
			case "travelinedata":
				sawRoot = true
				for i := 0; i < len(ty.Attr); i++ {
					attr := ty.Attr[i]

					switch attr.Name.Local {
					case "generationDate":
						t.GenerationDate = attr.Value
					}
				}
			case "NOCLinesRecord":
				var NOCLinesRecord NOCLinesRecord

				if err = d.DecodeElement(&NOCLinesRecord, &ty); err != nil {
					return err
				} else {
					t.NOCLinesRecords = append(t.NOCLinesRecords, NOCLinesRecord)
				}
			case "NOCTableRecord":
				var NOCTableRecord NOCTableRecord

				if err = d.DecodeElement(&NOCTableRecord, &ty); err != nil {
					return err
				} else {
					t.NOCTableRecords = append(t.NOCTableRecords, NOCTableRecord)
				}
			case "OperatorsRecord":
				var operatorRecord OperatorsRecord

				if err = d.DecodeElement(&operatorRecord, &ty); err != nil {
					return err
				} else {
					t.OperatorsRecords = append(t.OperatorsRecords, operatorRecord)
				}
			case "GroupsRecord":
				var groupRecord GroupsRecord

				if err = d.DecodeElement(&groupRecord, &ty); err != nil {
					return err
				} else {
					t.GroupsRecords = append(t.GroupsRecords, groupRecord)
				}
			case "ManagementDivisionsRecord":
				var managementRecord ManagementDivisionsRecord

				if err = d.DecodeElement(&managementRecord, &ty); err != nil {
					return err
				} else {
					t.ManagementDivisionsRecords = append(t.ManagementDivisionsRecords, managementRecord)
				}
			case "PublicNameRecord":
				var publicNameRecord PublicNameRecord

				if err = d.DecodeElement(&publicNameRecord, &ty); err != nil {
					return err
				} else {
					t.PublicNameRecords = append(t.PublicNameRecords, publicNameRecord)
				}
			}
		default:
		}
	}

	if !sawRoot {
		return io.ErrUnexpectedEOF
	}
	log.Info().Msgf("Successfully parsed document")
	log.Info().Msgf(" - Contains %d NOCLinesRecords", len(t.NOCLinesRecords))
	log.Info().Msgf(" - Contains %d NOCTableRecords", len(t.NOCTableRecords))
	log.Info().Msgf(" - Contains %d OperatorRecords", len(t.OperatorsRecords))
	log.Info().Msgf(" - Contains %d GroupsRecords", len(t.GroupsRecords))
	log.Info().Msgf(" - Contains %d ManagementDivisionsRecords", len(t.ManagementDivisionsRecords))
	log.Info().Msgf(" - Contains %d PublicNameRecords", len(t.PublicNameRecords))

	return nil
}
