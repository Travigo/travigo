package transxchange

import (
	"encoding/xml"
	"io"

	"github.com/rs/zerolog/log"
	"golang.org/x/net/html/charset"
)

func (transXChange *TransXChange) ParseFile(reader io.Reader) error {
	d := xml.NewDecoder(reader)
	d.CharsetReader = charset.NewReaderLabel

	// No element count is available up front, so use modest capacity hints.
	transXChange.StopPoints = make([]*StopPoint, 0, 64)
	transXChange.VehicleTypes = make([]*VehicleType, 0, 16)
	transXChange.Operators = make([]*Operator, 0, 4)
	transXChange.Routes = make([]*Route, 0, 16)
	transXChange.Services = make([]*Service, 0, 4)
	transXChange.JourneyPatternSections = make([]*JourneyPatternSection, 0, 64)
	transXChange.RouteSections = make([]*RouteSection, 0, 16)
	transXChange.VehicleJourneys = make([]*VehicleJourney, 0, 256)
	transXChange.ServicedOrganisations = make([]*ServicedOrganisation, 0, 4)

	for {
		tok, err := d.Token()
		// Performance Review [Set H] [PR062] [P1] (batch): A nil token can carry a decoding error,
		// so truncated XML is accepted as a successful partial document. A document
		// with no TransXChange root also bypasses Validate entirely. Require the expected
		// complete root and clean EOF, return all parse errors, and prevent dataset cleanup/
		// version publication on partial input. Cover missing roots and truncated documents.
		if tok == nil || err == io.EOF {
			// EOF means we're done.
			break
		} else if err != nil {
			log.Fatal().Msgf("Error decoding token: %s", err)
			return err
		}

		switch ty := tok.(type) {
		case xml.StartElement:
			if ty.Name.Local == "TransXChange" {
				for i := 0; i < len(ty.Attr); i++ {
					attr := ty.Attr[i]

					switch attr.Name.Local {
					case "CreationDateTime":
						transXChange.CreationDateTime = attr.Value
					case "ModificationDateTime":
						transXChange.ModificationDateTime = attr.Value
					case "SchemaVersion":
						transXChange.SchemaVersion = attr.Value
					case "FileName":
						transXChange.FileName = attr.Value
					}
				}

				validate := transXChange.Validate()
				if validate != nil {
					return validate
				}
			} else if ty.Name.Local == "StopPoint" {
				var stopPoint StopPoint

				if err = d.DecodeElement(&stopPoint, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					transXChange.StopPoints = append(transXChange.StopPoints, &stopPoint)
				}
			} else if ty.Name.Local == "Operator" || ty.Name.Local == "LicensedOperator" {
				var operator Operator

				if err = d.DecodeElement(&operator, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					transXChange.Operators = append(transXChange.Operators, &operator)
				}
			} else if ty.Name.Local == "Route" {
				var route Route

				if err = d.DecodeElement(&route, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					transXChange.Routes = append(transXChange.Routes, &route)
				}
			} else if ty.Name.Local == "Service" {
				var service Service

				if err = d.DecodeElement(&service, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					transXChange.Services = append(transXChange.Services, &service)
				}
			} else if ty.Name.Local == "JourneyPatternSection" {
				var jps JourneyPatternSection

				if err = d.DecodeElement(&jps, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					transXChange.JourneyPatternSections = append(transXChange.JourneyPatternSections, &jps)
				}
			} else if ty.Name.Local == "RouteSection" {
				var routeSection RouteSection

				if err = d.DecodeElement(&routeSection, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					transXChange.RouteSections = append(transXChange.RouteSections, &routeSection)
				}
			} else if ty.Name.Local == "VehicleType" {
				var vehicleType VehicleType

				if err = d.DecodeElement(&vehicleType, &ty); err != nil {
					log.Fatal().Msgf("Error decoding vehicle type: %s", err)
				} else {
					transXChange.VehicleTypes = append(transXChange.VehicleTypes, &vehicleType)
				}
			} else if ty.Name.Local == "VehicleJourney" {
				var vehicleJourney VehicleJourney

				if err = d.DecodeElement(&vehicleJourney, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					transXChange.VehicleJourneys = append(transXChange.VehicleJourneys, &vehicleJourney)
				}
			} else if ty.Name.Local == "ServicedOrganisation" {
				var org ServicedOrganisation

				if err = d.DecodeElement(&org, &ty); err != nil {
					log.Fatal().Msgf("Error decoding item: %s", err)
				} else {
					transXChange.ServicedOrganisations = append(transXChange.ServicedOrganisations, &org)
				}
			}
		default:
		}
	}

	log.Debug().Msgf("Successfully parsed document")
	log.Debug().Msgf(" - Last modified %s", transXChange.ModificationDateTime)
	log.Debug().Msgf(" - Contains %d operators", len(transXChange.Operators))
	log.Debug().Msgf(" - Contains %d services", len(transXChange.Services))
	log.Debug().Msgf(" - Contains %d routes", len(transXChange.Routes))
	log.Debug().Msgf(" - Contains %d route sections", len(transXChange.RouteSections))
	log.Debug().Msgf(" - Contains %d vehicle journeys", len(transXChange.VehicleJourneys))

	return nil
}
