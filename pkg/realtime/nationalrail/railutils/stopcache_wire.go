package railutils

import (
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/realtime/internal/cachewire"
)

const railStopFamily = "TVRS"
const railStopHeader = railStopFamily + "\x01"
const railStopWithServicesHeader = railStopFamily + "\x02"
const railStopWithAccessHeader = railStopFamily + "\x03"
const railStopWithAccessServicesHeader = railStopFamily + "\x04"
const missingRailStop = "N/A"

func encodeRailStopCache(stop *ctdf.Stop) (string, error) {
	if stop == nil {
		return missingRailStop, nil
	}
	if !validStopClock(stop.CreationDateTime) || !validStopClock(stop.ModificationDateTime) {
		return "", fmt.Errorf("invalid rail stop timestamp")
	}
	w := packRailStop(stop)
	if !validRailStop(&w) {
		// Exceptionally a source string is not UTF-8. Canonicalize the affected
		// fields as legacy readers saw them. No JSON is stored in Redis.
		b, err := json.Marshal(stop)
		if err != nil {
			return "", err
		}
		var clean ctdf.Stop
		if err = json.Unmarshal(b, &clean); err != nil {
			return "", err
		}
		w = packRailStop(&clean)
	}
	extended := hasStopAccessDetails(&w)
	header := railStopHeader
	switch {
	case extended && len(stop.Services) > 0:
		header = railStopWithAccessServicesHeader
	case extended:
		header = railStopWithAccessHeader
	case len(stop.Services) > 0:
		header = railStopWithServicesHeader
	}
	out := append(make([]byte, 0, len(header)+w.Msgsize()), header...)
	out, err := w.MarshalMsg(out)
	if err != nil {
		return "", err
	}
	if extended {
		out, err = appendRailStopAccess(out, &w)
		if err != nil {
			return "", err
		}
	}
	if len(stop.Services) > 0 {
		v := cachewire.StopServices{Services: make([]*cachewire.StopService, len(stop.Services))}
		for i, svc := range stop.Services {
			if svc != nil {
				v.Services[i], err = packStopService(svc)
				if err != nil {
					return "", err
				}
			}
		}
		out, err = v.MarshalMsg(out)
		if err != nil {
			return "", err
		}
	}
	if len(out) > cachewire.MaxPayloadBytes {
		return "", fmt.Errorf("rail stop exceeds Redis string limit")
	}
	return string(out), nil
}

func decodeRailStopCache(raw string) *ctdf.Stop {
	if raw == missingRailStop {
		return nil
	}
	if !strings.HasPrefix(raw, railStopFamily) {
		var stop *ctdf.Stop
		_ = json.Unmarshal([]byte(raw), &stop)
		return stop
	}
	if len(raw) < len(railStopHeader) || len(raw) > cachewire.MaxPayloadBytes {
		return nil
	}
	var extended, services bool
	switch raw[:len(railStopHeader)] {
	case railStopHeader:
		// The original record has no suffix.
	case railStopWithServicesHeader:
		services = true
	case railStopWithAccessHeader:
		extended = true
	case railStopWithAccessServicesHeader:
		extended, services = true, true
	default:
		return nil
	}
	var wire cachewire.RailStop
	remainder, err := wire.UnmarshalMsg([]byte(raw[len(railStopHeader):]))
	if err != nil {
		return nil
	}
	if extended {
		remainder, err = readRailStopAccess(remainder, &wire)
		if err != nil {
			return nil
		}
	}
	if !validRailStop(&wire) {
		return nil
	}
	stop, err := unpackRailStop(&wire)
	if err != nil {
		return nil
	}
	if services {
		var v cachewire.StopServices
		remainder, err = v.UnmarshalMsg(remainder)
		if err != nil {
			return nil
		}
		stop.Services = make([]*ctdf.Service, len(v.Services))
		for i, svc := range v.Services {
			if svc != nil {
				stop.Services[i], err = unpackStopService(svc)
				if err != nil {
					return nil
				}
			}
		}
	}
	if len(remainder) != 0 {
		return nil
	}
	return stop
}

// Retain the JSON timestamp's clock and numeric offset, including the
// local-zone behavior during parsing. Mongo normally supplies UTC times.
func validStopClock(value time.Time) bool {
	_, offset := value.Zone()
	return value.Year() >= 0 && value.Year() <= 9999 && offset > -86400 && offset < 86400
}

func packRailStop(stop *ctdf.Stop) cachewire.RailStop {
	wire := cachewire.RailStop{
		PrimaryIdentifier: stop.PrimaryIdentifier, OtherIdentifiers: stop.OtherIdentifiers,
		CreationDateTime:     stop.CreationDateTime.Format(time.RFC3339Nano),
		ModificationDateTime: stop.ModificationDateTime.Format(time.RFC3339Nano),
		PrimaryName:          stop.PrimaryName, Descriptor: stop.Descriptor, Website: stop.Website,
		LocationType: stop.LocationType, PlatformCode: stop.PlatformCode, WheelchairBoarding: stop.WheelchairBoarding,
		Accessibility: (*cachewire.Accessibility)(stop.Accessibility), TransportTypes: stop.TransportTypes,
		Timezone: stop.Timezone, Location: packRailLocation(stop.Location), Active: stop.Active,
	}
	if ds := stop.DataSource; ds != nil {
		wire.DataSource = &cachewire.DataSource{OriginalFormat: ds.OriginalFormat, ProviderName: ds.ProviderName, ProviderID: ds.ProviderID, DatasetID: ds.DatasetID, Timestamp: ds.Timestamp}
	}
	if stop.OtherIdentifiers != nil {
		wire.Present |= cachewire.IdentifiersPresent
	}
	if stop.TransportTypes != nil {
		wire.Present |= cachewire.TransportTypesPresent
	}
	if stop.Services != nil {
		wire.Present |= cachewire.ServicesPresent
	}
	if stop.AccessibilityPathways != nil {
		wire.Present |= cachewire.PathwaysPresent
		wire.AccessibilityPathways = make([]cachewire.Pathway, len(stop.AccessibilityPathways))
		for i, p := range stop.AccessibilityPathways {
			wire.AccessibilityPathways[i] = cachewire.Pathway(p)
		}
	}
	if stop.Associations != nil {
		wire.Present |= cachewire.AssociationsPresent
		wire.Associations = make([]*cachewire.Association, len(stop.Associations))
		for i, a := range stop.Associations {
			wire.Associations[i] = (*cachewire.Association)(a)
		}
	}
	if stop.Platforms != nil {
		wire.Present |= cachewire.PlatformsPresent
		wire.Platforms = make([]*cachewire.Platform, len(stop.Platforms))
		for i, p := range stop.Platforms {
			if p != nil {
				wire.Platforms[i] = &cachewire.Platform{PrimaryIdentifier: p.PrimaryIdentifier, PrimaryName: p.PrimaryName, Location: packRailLocation(p.Location), Accessibility: (*cachewire.Accessibility)(p.Accessibility)}
			}
		}
	}
	if stop.Entrances != nil {
		wire.Present |= cachewire.EntrancesPresent
		wire.Entrances = make([]*cachewire.Entrance, len(stop.Entrances))
		for i, e := range stop.Entrances {
			if e != nil {
				wire.Entrances[i] = &cachewire.Entrance{PrimaryIdentifier: e.PrimaryIdentifier, PrimaryName: e.PrimaryName, Location: packRailLocation(e.Location)}
			}
		}
	}
	return wire
}

func packRailLocation(location *ctdf.Location) *cachewire.Location {
	if location == nil {
		return nil
	}
	return &cachewire.Location{Type: location.Type, Coordinates: location.Coordinates, CoordinatesPresent: location.Coordinates != nil}
}

func unpackRailStop(wire *cachewire.RailStop) (*ctdf.Stop, error) {
	created, err := time.Parse(time.RFC3339Nano, wire.CreationDateTime)
	if err != nil {
		return nil, fmt.Errorf("cached stop creation time: %w", err)
	}
	modified, err := time.Parse(time.RFC3339Nano, wire.ModificationDateTime)
	if err != nil {
		return nil, fmt.Errorf("cached stop modification time: %w", err)
	}
	stop := &ctdf.Stop{
		PrimaryIdentifier: wire.PrimaryIdentifier, OtherIdentifiers: restoreRailSlice(wire.OtherIdentifiers, wire.Present&cachewire.IdentifiersPresent != 0),
		CreationDateTime: created, ModificationDateTime: modified,
		PrimaryName: wire.PrimaryName, Descriptor: wire.Descriptor, Website: wire.Website,
		LocationType: wire.LocationType, PlatformCode: wire.PlatformCode, WheelchairBoarding: wire.WheelchairBoarding,
		Accessibility: (*ctdf.AccessibilityProfile)(wire.Accessibility), TransportTypes: restoreRailSlice(wire.TransportTypes, wire.Present&cachewire.TransportTypesPresent != 0),
		Timezone: wire.Timezone, Location: unpackRailLocation(wire.Location), Active: wire.Active,
	}
	if ds := wire.DataSource; ds != nil {
		stop.DataSource = &ctdf.DataSourceReference{OriginalFormat: ds.OriginalFormat, ProviderName: ds.ProviderName, ProviderID: ds.ProviderID, DatasetID: ds.DatasetID, Timestamp: ds.Timestamp}
	}
	if wire.Present&cachewire.ServicesPresent != 0 {
		stop.Services = []*ctdf.Service{}
	}
	if wire.Present&cachewire.PathwaysPresent != 0 {
		stop.AccessibilityPathways = make([]ctdf.AccessibilityPathway, len(wire.AccessibilityPathways))
		for i, p := range wire.AccessibilityPathways {
			stop.AccessibilityPathways[i] = ctdf.AccessibilityPathway(p)
		}
	}
	if wire.Present&cachewire.AssociationsPresent != 0 {
		stop.Associations = make([]*ctdf.Association, len(wire.Associations))
		for i, a := range wire.Associations {
			stop.Associations[i] = (*ctdf.Association)(a)
		}
	}
	if wire.Present&cachewire.PlatformsPresent != 0 {
		stop.Platforms = make([]*ctdf.StopPlatform, len(wire.Platforms))
		for i, p := range wire.Platforms {
			if p != nil {
				stop.Platforms[i] = &ctdf.StopPlatform{PrimaryIdentifier: p.PrimaryIdentifier, PrimaryName: p.PrimaryName, Location: unpackRailLocation(p.Location), Accessibility: (*ctdf.AccessibilityProfile)(p.Accessibility)}
			}
		}
	}
	if wire.Present&cachewire.EntrancesPresent != 0 {
		stop.Entrances = make([]*ctdf.StopEntrance, len(wire.Entrances))
		for i, e := range wire.Entrances {
			if e != nil {
				stop.Entrances[i] = &ctdf.StopEntrance{PrimaryIdentifier: e.PrimaryIdentifier, PrimaryName: e.PrimaryName, Location: unpackRailLocation(e.Location)}
			}
		}
	}
	return stop, nil
}

func unpackRailLocation(location *cachewire.Location) *ctdf.Location {
	if location == nil {
		return nil
	}
	return &ctdf.Location{Type: location.Type, Coordinates: restoreRailSlice(location.Coordinates, location.CoordinatesPresent)}
}

func restoreRailSlice[T any](value []T, present bool) []T {
	if value == nil && present {
		return []T{}
	}
	return value
}

func validRailStrings(values ...string) bool {
	for _, value := range values {
		if !utf8.ValidString(value) {
			return false
		}
	}
	return true
}

func finiteRailNumber(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }

func validRailLocation(location *cachewire.Location) bool {
	if location == nil {
		return true
	}
	for _, coordinate := range location.Coordinates {
		if !finiteRailNumber(coordinate) {
			return false
		}
	}
	return utf8.ValidString(location.Type)
}

func validRailStop(stop *cachewire.RailStop) bool {
	if !validRailStrings(stop.PrimaryIdentifier, stop.PrimaryName, stop.Descriptor, stop.Website,
		stop.LocationType, stop.PlatformCode, stop.WheelchairBoarding, stop.Timezone) ||
		!validRailStrings(stop.OtherIdentifiers...) ||
		!validRailAccessibility(stop.Accessibility) || !validRailLocation(stop.Location) {
		return false
	}
	if ds := stop.DataSource; ds != nil && !validRailStrings(ds.OriginalFormat, ds.ProviderName, ds.ProviderID, ds.DatasetID, ds.Timestamp) {
		return false
	}
	for _, mode := range stop.TransportTypes {
		if !utf8.ValidString(string(mode)) {
			return false
		}
	}
	for _, p := range stop.AccessibilityPathways {
		if !validRailStrings(p.Identifier, p.FromStopRef, p.ToStopRef, string(p.Mode), p.SignpostedAs, p.ReversedSignpostedAs) ||
			!finiteRailNumber(p.LengthMetres) || !finiteRailNumber(p.MaximumSlope) || !finiteRailNumber(p.MinimumWidthMetres) {
			return false
		}
	}
	for _, association := range stop.Associations {
		if association != nil && !validRailStrings(association.Type, association.AssociatedIdentifier) {
			return false
		}
	}
	for _, platform := range stop.Platforms {
		if platform != nil && (!validRailStrings(platform.PrimaryIdentifier, platform.PrimaryName) || !validRailLocation(platform.Location) || !validRailAccessibility(platform.Accessibility)) {
			return false
		}
	}
	for _, entrance := range stop.Entrances {
		if entrance != nil && (!validRailStrings(entrance.PrimaryIdentifier, entrance.PrimaryName) || !validRailLocation(entrance.Location)) {
			return false
		}
	}
	return true
}

func validRailAccessibility(profile *cachewire.Accessibility) bool {
	if profile == nil {
		return true
	}
	if !validRailStrings(profile.SuitableFor...) {
		return false
	}
	for _, day := range profile.AssistanceTimes {
		if !validRailStrings(day.Days...) || !validRailStrings(day.BankHolidays...) {
			return false
		}
		for _, band := range day.Timebands {
			if !validRailStrings(band.StartTime, band.EndTime) {
				return false
			}
		}
	}
	return validRailStrings(
		profile.AssistanceOperatorRef, profile.AssistanceBookingPhoneNumber, string(profile.HighFloor),
		profile.HoistOperatingRadius, profile.RampBearingCapacity,
		string(profile.MobilityImpairedAccess), string(profile.WheelchairAccess), string(profile.StepFreeAccess),
		string(profile.LiftFreeAccess), string(profile.EscalatorFreeAccess), string(profile.ServicesUsuallyAccessible),
		string(profile.LowFloor), string(profile.Ramp), string(profile.Hoist),
		string(profile.AssistanceAvailable), profile.AssistanceAvailabilityCondition, profile.AssistanceRequired,
		profile.AssistedBoardingLocation, string(profile.AudioInformation), string(profile.AudioForHearingImpaired),
		string(profile.VisualInformation), string(profile.VisualForVisuallyImpaired), string(profile.TactileGuidance),
		string(profile.LargePrintInformation), string(profile.GuideDogsAllowed), string(profile.AutomaticDoors),
		profile.BoardingHeight, profile.PlatformGap, profile.AccessAreaWidth,
		profile.AccessAreaHeight, profile.WheelchairTurningCircle, profile.Note,
		profile.InformationURL,
	)
}

func packStopService(s *ctdf.Service) (*cachewire.StopService, error) {
	if !validStopClock(s.CreationDateTime) || !validStopClock(s.ModificationDateTime) {
		return nil, fmt.Errorf("invalid service clock")
	}
	w := &cachewire.StopService{
		PrimaryIdentifier:    cachewire.Text(s.PrimaryIdentifier),
		ServiceName:          cachewire.Text(s.ServiceName),
		Description:          cachewire.Text(s.Description),
		Website:              cachewire.Text(s.Website),
		NetworkRef:           cachewire.Text(s.NetworkRef),
		OperatorRef:          cachewire.Text(s.OperatorRef),
		BrandColour:          cachewire.Text(s.BrandColour),
		SecondaryBrandColour: cachewire.Text(s.SecondaryBrandColour),
		BrandIcon:            cachewire.Text(s.BrandIcon),
		BrandDisplayMode:     cachewire.Text(s.BrandDisplayMode),
		CreationDateTime:     s.CreationDateTime.Format(time.RFC3339Nano),
		ModificationDateTime: s.ModificationDateTime.Format(time.RFC3339Nano),
		TransportType:        ctdf.TransportType(cachewire.Text(string(s.TransportType))),
		IdentifiersSet:       s.OtherIdentifiers != nil,
		RoutesSet:            s.Routes != nil,
		OverridesSet:         s.StopNameOverrides != nil,
	}
	if ds := s.DataSource; ds != nil {
		w.DataSource = &cachewire.DataSource{OriginalFormat: cachewire.Text(ds.OriginalFormat), ProviderName: cachewire.Text(ds.ProviderName), ProviderID: cachewire.Text(ds.ProviderID), DatasetID: cachewire.Text(ds.DatasetID), Timestamp: cachewire.Text(ds.Timestamp)}
	}
	for _, id := range s.OtherIdentifiers {
		w.OtherIdentifiers = append(w.OtherIdentifiers, cachewire.Text(id))
	}
	for _, r := range s.Routes {
		w.Routes = append(w.Routes, cachewire.ServiceRoute{Origin: cachewire.Text(r.Origin), Destination: cachewire.Text(r.Destination), Description: cachewire.Text(r.Description)})
	}
	if w.OverridesSet {
		w.StopNameOverrides = make(map[string]string, len(s.StopNameOverrides))
		for _, k := range slices.Sorted(maps.Keys(s.StopNameOverrides)) {
			w.StopNameOverrides[cachewire.Text(k)] = cachewire.Text(s.StopNameOverrides[k])
		}
	}
	return w, nil
}
func unpackStopService(w *cachewire.StopService) (*ctdf.Service, error) {
	s := &ctdf.Service{
		PrimaryIdentifier:    w.PrimaryIdentifier,
		ServiceName:          w.ServiceName,
		Description:          w.Description,
		Website:              w.Website,
		NetworkRef:           w.NetworkRef,
		OperatorRef:          w.OperatorRef,
		BrandColour:          w.BrandColour,
		SecondaryBrandColour: w.SecondaryBrandColour,
		BrandIcon:            w.BrandIcon,
		BrandDisplayMode:     w.BrandDisplayMode,
		TransportType:        w.TransportType,
	}
	var err error
	s.CreationDateTime, err = time.Parse(time.RFC3339Nano, w.CreationDateTime)
	if err != nil {
		return nil, err
	}
	s.ModificationDateTime, err = time.Parse(time.RFC3339Nano, w.ModificationDateTime)
	if err != nil {
		return nil, err
	}
	if ds := w.DataSource; ds != nil {
		s.DataSource = &ctdf.DataSourceReference{OriginalFormat: ds.OriginalFormat, ProviderName: ds.ProviderName, ProviderID: ds.ProviderID, DatasetID: ds.DatasetID, Timestamp: ds.Timestamp}
	}
	if w.IdentifiersSet {
		s.OtherIdentifiers = restoreRailSlice(w.OtherIdentifiers, true)
	}
	if w.RoutesSet {
		s.Routes = make([]ctdf.Route, len(w.Routes))
		for i, r := range w.Routes {
			s.Routes[i] = ctdf.Route(r)
		}
	}
	if w.OverridesSet {
		s.StopNameOverrides = w.StopNameOverrides
		if s.StopNameOverrides == nil {
			s.StopNameOverrides = map[string]string{}
		}
	}
	return s, nil
}

// An extended stop has an extra tuple per non-nil assessment, in stop then
// platform order. The original tuples remain unchanged for older feeds.
func railAssessments(stop *cachewire.RailStop) iter.Seq[*cachewire.Accessibility] {
	return func(yield func(*cachewire.Accessibility) bool) {
		if stop.Accessibility != nil && !yield(stop.Accessibility) {
			return
		}
		for _, p := range stop.Platforms {
			if p != nil && p.Accessibility != nil && !yield(p.Accessibility) {
				return
			}
		}
	}
}

// An extended record stores one set of details per non-nil assessment,
// in the same order as the stop and its platforms in the original record.
func appendRailStopAccess(out []byte, wire *cachewire.RailStop) ([]byte, error) {
	for profile := range railAssessments(wire) {
		extra := packStopAccess(profile)
		var err error
		out, err = extra.MarshalMsg(out)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func readRailStopAccess(data []byte, wire *cachewire.RailStop) ([]byte, error) {
	for profile := range railAssessments(wire) {
		var extra cachewire.StopAccess
		var err error
		data, err = extra.UnmarshalMsg(data)
		if err != nil {
			return nil, err
		}
		unpackStopAccess(profile, &extra)
	}
	if !hasStopAccessDetails(wire) {
		return nil, fmt.Errorf("extended rail stop has no accessibility details")
	}
	return data, nil
}

func hasStopAccessDetails(stop *cachewire.RailStop) bool {
	for a := range railAssessments(stop) {
		if len(a.AssistanceTimes) > 0 || a.AssistanceOperatorRef != "" || a.AssistanceBookingPhoneNumber != "" ||
			a.HighFloor != "" || a.HoistOperatingRadius != "" || a.RampBearingCapacity != "" || len(a.SuitableFor) > 0 {
			return true
		}
	}
	return false
}

func packStopAccess(a *cachewire.Accessibility) cachewire.StopAccess {
	extra := cachewire.StopAccess{
		AssistanceOperatorRef: a.AssistanceOperatorRef, AssistanceBookingPhoneNumber: a.AssistanceBookingPhoneNumber,
		HighFloor: a.HighFloor, HoistOperatingRadius: a.HoistOperatingRadius, RampBearingCapacity: a.RampBearingCapacity,
		SuitableFor: a.SuitableFor,
	}
	for _, day := range a.AssistanceTimes {
		d := cachewire.AssistanceDay{Days: day.Days, BankHolidays: day.BankHolidays}
		for _, band := range day.Timebands {
			d.Timebands = append(d.Timebands, cachewire.AssistanceTimeband(band))
		}
		extra.AssistanceTimes = append(extra.AssistanceTimes, d)
	}
	return extra
}

func unpackStopAccess(a *cachewire.Accessibility, extra *cachewire.StopAccess) {
	a.AssistanceOperatorRef = extra.AssistanceOperatorRef
	a.AssistanceBookingPhoneNumber = extra.AssistanceBookingPhoneNumber
	a.HighFloor = extra.HighFloor
	a.HoistOperatingRadius = extra.HoistOperatingRadius
	a.RampBearingCapacity = extra.RampBearingCapacity
	a.SuitableFor = extra.SuitableFor
	for _, day := range extra.AssistanceTimes {
		d := ctdf.AssistanceDay{Days: day.Days, BankHolidays: day.BankHolidays}
		for _, band := range day.Timebands {
			d.Timebands = append(d.Timebands, ctdf.AssistanceTimeband(band))
		}
		a.AssistanceTimes = append(a.AssistanceTimes, d)
	}
}
