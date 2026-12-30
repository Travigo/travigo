package journeyplanner

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func fareTravelDateWithinLastValidDay(travelTime, lastValidDay time.Time, journey *ctdf.Journey) bool {
	if travelTime.IsZero() || lastValidDay.IsZero() {
		return true
	}
	travelDate := fareRailCalendarDate(travelTime, journey)
	lastDate := time.Date(lastValidDay.Year(), lastValidDay.Month(), lastValidDay.Day(), 0, 0, 0, 0, time.UTC)
	return !travelDate.After(lastDate)
}

func fareRailConditionDescriptions(conditions *ctdf.FareRailConditions) []string {
	values := make([]string, 0, len(conditions.Restrictions)+len(conditions.AdvancePurchase)+len(conditions.TOCSpecificTickets)+1)
	if conditions.Route != nil && conditions.Route.Description != "" {
		values = append(values, "Rail route: "+conditions.Route.Description)
	}
	for _, restriction := range conditions.Restrictions {
		if restriction.Description != "" {
			values = append(values, "Rail restriction: "+restriction.Description)
		} else if restriction.OutwardDescription != "" {
			values = append(values, "Rail restriction: "+restriction.OutwardDescription)
		}
		if restriction.ReturnDescription != "" {
			values = append(values, "Return restriction: "+restriction.ReturnDescription)
		}
	}
	for _, advancePurchase := range conditions.AdvancePurchase {
		message := "Advance-purchase booking conditions apply"
		switch advancePurchase.CheckType {
		case "0":
			message += "; book by " + advancePurchase.BookingDate.Format("2 Jan 2006")
			if advancePurchase.HasBookingTime {
				message += fmt.Sprintf(" at %02d:%02d", advancePurchase.BookingTime/60, advancePurchase.BookingTime%60)
			}
		case "1":
			message += fmt.Sprintf("; book at least %d hours before departure", advancePurchase.AdvanceHours)
		case "2":
			message += fmt.Sprintf("; book at least %d days before departure", advancePurchase.AdvanceDays)
		}
		if advancePurchase.TOCCode != "" {
			message += " for TOC " + advancePurchase.TOCCode
		}
		values = append(values, message)
	}
	for _, tocTicket := range conditions.TOCSpecificTickets {
		if tocTicket.Direction == "R" {
			continue
		}
		message := "TOC-specific ticket condition"
		if tocTicket.TOCType == "M" {
			message = "Ticket requires main TOC " + tocTicket.TOCCode
		} else if tocTicket.TOCCode != "" {
			message = "Ticket permits connecting TOC " + tocTicket.TOCCode + " when a main TOC is used"
		}
		if tocTicket.SleeperRequired {
			message += "; sleeper accommodation required"
		}
		if len(tocTicket.StockList) > 0 {
			message += "; stock type is restricted"
		}
		values = append(values, message)
	}
	return values
}

func fareRailConditionsMatch(catalogue *fareCatalogue, conditions *ctdf.FareRailConditions, segment effectiveFareSegment, minimumFareApplies *bool) (bool, string) {
	journey, item := segment.item.Journey, segment.item
	travelTime, _ := fareItemValidationTimes(item)
	if travelTime.IsZero() {
		return true, "Rail restrictions depend on a journey date or time that is unavailable."
	}
	date := fareLocalJourneyTime(travelTime, journey)
	dateOnly := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
	partialReasons := make([]string, 0)
	for _, condition := range conditions.AdvancePurchase {
		if !fareDateWithinRange(dateOnly, condition.ValidFrom, condition.ValidTo) {
			continue
		}
		if condition.TOCCode != "" {
			operatorMatches, operatorKnown := fareJourneyContainsTOC(segment, condition.TOCCode)
			if !operatorKnown {
				partialReasons = append(partialReasons, "An advance-purchase deadline depends on an operator code that is not linked to this journey.")
				continue
			}
			if !operatorMatches {
				continue
			}
		}
		timezone := ""
		if journey != nil {
			timezone = journey.DepartureTimezone
		}
		eligible, known := fareAdvancePurchaseEligible(condition, item.StartTime, timezone, time.Now())
		if !known {
			partialReasons = append(partialReasons, "An advance-purchase deadline could not be evaluated from the journey time.")
		} else if !eligible {
			return false, ""
		}
	}
	if len(conditions.TOCSpecificTickets) > 0 {
		for _, original := range segment.originalItems {
			if original.Journey == nil || original.Journey.OperatorRef == "" {
				return true, "The train operator could not be verified."
			}
		}
		eligible, known, stockUnresolved := fareTOCSpecificTicketMatches(segment, conditions.TOCSpecificTickets, dateOnly)
		if !known {
			partialReasons = append(partialReasons, "TOC-specific ticket conditions could not be checked against all journey operators.")
		} else if !eligible {
			return false, ""
		}
		if stockUnresolved {
			partialReasons = append(partialReasons, "A TOC-specific ticket depends on sleeper or rolling-stock details that are not present in the journey.")
		}
	}
	if conditions.RouteCode != "" && conditions.RouteCode != "00000" {
		if conditions.Route == nil {
			partialReasons = append(partialReasons, "The route description is missing for this fare's route code.")
		} else if journey == nil {
			partialReasons = append(partialReasons, "The route code could not be checked because journey calls are unavailable.")
		} else {
			for _, routeLocation := range conditions.Route.Locations {
				found := false
				known := true
				calls := segment.coveredCalls
				for _, call := range calls {
					var matches, resolved bool
					if routeLocation.CRS != "" {
						matches, resolved = fareJourneyCallMatchesCRS(catalogue, call, routeLocation.CRS)
					} else {
						matches, resolved = fareJourneyCallMatchesNLC(catalogue, call, routeLocation.NLC)
					}
					known = known && resolved
					found = found || matches
				}
				if routeLocation.IncludeExclude == "E" && found {
					return false, ""
				}
				if !known && !found {
					partialReasons = append(partialReasons, "An explicit route location could not be resolved against the journey stops.")
				} else if routeLocation.IncludeExclude == "I" && !found {
					return false, ""
				}
			}
		}
		partialReasons = append(partialReasons, "National Rail permitted-route rules are not available in RSPS5045 and have not been checked.")
	}
	for _, calendar := range conditions.TicketCalendars {
		if calendar.RouteCode != "" && calendar.RouteCode != conditions.RouteCode {
			continue
		}
		if !fareDateWithinRange(dateOnly, calendar.ValidFrom, calendar.ValidTo) || !fareRailDateBandsMatch(date, []ctdf.FareRailDateBand{{FromMonthDay: calendar.FromMonthDay, ToMonthDay: calendar.ToMonthDay, Days: calendar.Days}}) {
			continue
		}
		if calendar.Country != "" {
			partialReasons = append(partialReasons, "A ticket calendar is country-specific, but the journey's fare-location country is not known.")
			continue
		}
		switch calendar.Type {
		case "I":
			return false, ""
		case "D":
			partialReasons = append(partialReasons, "A ticket calendar marks this travel date as restricted.")
		case "S":
			partialReasons = append(partialReasons, "A supplement calendar applies to this ticket.")
		default:
			partialReasons = append(partialReasons, "The ticket calendar type is not recognized.")
		}
	}
	trainUID := ""
	joinedFareLeg := len(segment.originalItems) > 1
	if journey != nil {
		trainUID = strings.TrimSpace(journey.OtherIdentifiers["TrainUID"])
	}
	for _, restriction := range conditions.Restrictions {
		if !fareDateWithinRange(dateOnly, restriction.ValidFrom, restriction.ValidTo) || !fareRailDateBandsMatch(date, restriction.DateBands) {
			continue
		}
		if len(restriction.RouteLocations) > 0 {
			applies, known := fareRestrictionRouteLocationsMatch(catalogue, segment, restriction.RouteLocations)
			if !known {
				partialReasons = append(partialReasons, "A rail restriction location could not be resolved against the journey stops.")
				continue
			}
			if !applies {
				continue
			}
		}
		if joinedFareLeg {
			if !restriction.ChangeAllowed {
				return false, ""
			}
			if len(restriction.AllowedChangeLocations) > 0 {
				allowed, known := fareRestrictionAllowedChangesMatch(catalogue, segment, restriction.AllowedChangeLocations)
				if !known {
					partialReasons = append(partialReasons, "A transfer location could not be checked against the restriction's allowed change locations.")
				} else if !allowed {
					return false, ""
				}
			}
		}
		partialReasons = append(partialReasons, restriction.Unsupported...)
		mode := restriction.OutwardMode
		if segment.inbound {
			mode = restriction.ReturnMode
		}
		if len(restriction.TrainRestrictions) > 0 {
			trainMatched := false
			activeTrainRules := 0
			trainKnown := trainUID != ""
			trainRulesKnown := trainKnown && !joinedFareLeg
			for _, trainRestriction := range restriction.TrainRestrictions {
				if segment.oppositeDirection(trainRestriction.OutRet) || !fareRailDateBandsMatch(date, trainRestriction.DateBands) {
					continue
				}
				activeTrainRules++
				if trainRestriction.Sleeper {
					trainRulesKnown = false
					partialReasons = append(partialReasons, "A sleeper-only train restriction cannot be resolved from this timetable record.")
					continue
				}
				if trainRestriction.Quota {
					trainRulesKnown = false
					partialReasons = append(partialReasons, "A quota-controlled train restriction requires reservation inventory.")
					continue
				}
				if trainKnown && trainRestriction.TrainUID == trainUID {
					trainMatched = true
				}
			}
			if activeTrainRules > 0 {
				if mode != "P" && mode != "N" {
					partialReasons = append(partialReasons, "A rail restriction has an unsupported positive/negative mode.")
				} else if joinedFareLeg {
					partialReasons = append(partialReasons, "A train restriction could not be confirmed across a fare leg joined from multiple scheduled journeys.")
				} else if !trainKnown {
					partialReasons = append(partialReasons, "A train restriction could not be matched because the journey has no National Rail Train UID.")
				} else if trainRulesKnown && mode == "P" && !trainMatched {
					return false, ""
				} else if mode == "N" && trainMatched {
					return false, ""
				}
			}
		}
		if len(restriction.TimeRestrictions) > 0 {
			for _, timeRestriction := range restriction.TimeRestrictions {
				if segment.oppositeDirection(timeRestriction.OutRet) || !fareRailDateBandsMatch(date, timeRestriction.DateBands) {
					continue
				}
				if timeRestriction.TimetableType == "A" {
					partialReasons = append(partialReasons, "A rail time restriction requires actual running times.")
					continue
				}
				if timeRestriction.TimetableType != "T" {
					partialReasons = append(partialReasons, "A rail time restriction has an unsupported timetable type.")
					continue
				}
				if timeRestriction.TrainType != "" {
					partialReasons = append(partialReasons, "A rail time restriction depends on a train sector type.")
					continue
				}
				if len(timeRestriction.TOCCodes) > 0 {
					operatorMatches, operatorKnown := fareJourneyOperatorMatches(segment, timeRestriction.TOCCodes)
					if !operatorKnown {
						partialReasons = append(partialReasons, "A rail time restriction depends on an operator code that is not linked to this journey.")
						continue
					}
					if !operatorMatches {
						continue
					}
				}
				matched, known := fareTimeRestrictionMatches(catalogue, segment, timeRestriction)
				if !known {
					partialReasons = append(partialReasons, "A station-specific rail time restriction could not be resolved to a fare location.")
					continue
				}
				if matched && joinedFareLeg {
					partialReasons = append(partialReasons, "A time restriction could not be confirmed across a fare leg joined from multiple scheduled journeys.")
					continue
				}
				if matched {
					if timeRestriction.MinimumFare {
						if minimumFareApplies != nil {
							*minimumFareApplies = true
						}
						continue
					}
					return false, ""
				}
			}
		}
	}
	return true, strings.Join(uniqueFareNames(partialReasons), " ")
}

func fareAdvancePurchaseEligible(condition ctdf.FareRailAdvancePurchase, departure time.Time, timezone string, now time.Time) (bool, bool) {
	if departure.IsZero() || now.IsZero() {
		return false, false
	}
	location := time.UTC
	if timezone != "" {
		if parsed, err := time.LoadLocation(timezone); err == nil {
			location = parsed
		}
	}
	departure = departure.In(location)
	now = now.In(location)
	var deadline time.Time
	switch condition.CheckType {
	case "0":
		if condition.BookingDate.IsZero() || !condition.HasBookingTime {
			return false, false
		}
		deadline = time.Date(condition.BookingDate.Year(), condition.BookingDate.Month(), condition.BookingDate.Day(), condition.BookingTime/60, condition.BookingTime%60, 0, 0, location)
	case "1":
		if condition.AdvanceHours <= 0 {
			return false, false
		}
		deadline = departure.Add(-time.Duration(condition.AdvanceHours) * time.Hour)
	case "2":
		if condition.AdvanceDays <= 0 || !condition.HasBookingTime {
			return false, false
		}
		bookingDay := departure.AddDate(0, 0, -condition.AdvanceDays)
		bookingHour, bookingMinute := condition.BookingTime/60, condition.BookingTime%60
		deadline = time.Date(bookingDay.Year(), bookingDay.Month(), bookingDay.Day(), bookingHour, bookingMinute, 0, 0, location)
	default:
		return false, false
	}
	return !now.After(deadline), true
}

func fareTOCSpecificTicketMatches(segment effectiveFareSegment, conditions []ctdf.FareRailTOCTicket, travelDate time.Time) (eligible, known, stockUnresolved bool) {
	journey := segment.item.Journey
	if journey == nil {
		return false, false, false
	}
	active := make([]ctdf.FareRailTOCTicket, 0, len(conditions))
	for _, condition := range conditions {
		if segment.oppositeDirection(condition.Direction) || (condition.Direction != "O" && condition.Direction != "R" && condition.Direction != "B") || !fareDateWithinRange(travelDate, condition.ValidFrom, condition.ValidTo) {
			continue
		}
		active = append(active, condition)
	}
	if len(active) == 0 {
		return true, true, false
	}
	operatorRefs := segment.operatorRefs
	tocCodes := make(map[string]bool, len(operatorRefs))
	for _, operatorRef := range operatorRefs {
		operatorRef = strings.ToUpper(strings.TrimSpace(operatorRef))
		if strings.HasPrefix(operatorRef, "GB-TOC-") {
			tocCodes[strings.TrimPrefix(operatorRef, "GB-TOC-")] = true
		} else if operatorRef != "" {
			return false, false, false
		}
	}
	if len(tocCodes) == 0 {
		return false, false, false
	}
	mainTOCs := make(map[string]bool)
	connectingTOCs := make(map[string]bool)
	allConnectingTOCs := false
	for _, condition := range active {
		code := strings.ToUpper(strings.TrimSpace(condition.TOCCode))
		switch condition.TOCType {
		case "M":
			if code == "" {
				return false, false, false
			}
			mainTOCs[code] = true
		case "C":
			if code == "" {
				allConnectingTOCs = true
			} else {
				connectingTOCs[code] = true
			}
		default:
			return false, false, false
		}
		if condition.SleeperRequired || len(condition.StockList) > 0 {
			stockUnresolved = true
		}
	}
	mainUsed := false
	for code := range tocCodes {
		if mainTOCs[code] {
			mainUsed = true
		}
	}
	if len(mainTOCs) > 0 && !mainUsed {
		return false, true, stockUnresolved
	}
	for code := range tocCodes {
		if mainTOCs[code] {
			continue
		}
		if (!connectingTOCs[code] && !allConnectingTOCs) || !mainUsed {
			return false, true, stockUnresolved
		}
	}
	return true, true, stockUnresolved
}

func fareJourneyContainsTOC(segment effectiveFareSegment, tocCode string) (bool, bool) {
	operatorRefs := segment.operatorRefs
	if len(operatorRefs) == 0 {
		return false, false
	}
	found := false
	for _, operatorRef := range operatorRefs {
		operatorRef = strings.ToUpper(strings.TrimSpace(operatorRef))
		if !strings.HasPrefix(operatorRef, "GB-TOC-") {
			if operatorRef != "" {
				return false, false
			}
			continue
		}
		found = found || strings.TrimPrefix(operatorRef, "GB-TOC-") == strings.ToUpper(strings.TrimSpace(tocCode))
	}
	return found, true
}

func fareRestrictionRouteLocationsMatch(catalogue *fareCatalogue, segment effectiveFareSegment, locations []string) (bool, bool) {
	journey := segment.item.Journey
	if len(locations) == 0 {
		return true, true
	}
	if journey == nil {
		return false, false
	}
	known := true
	calls := segment.coveredCalls
	for _, location := range locations {
		for _, call := range calls {
			matches, resolved := fareJourneyCallMatchesCRS(catalogue, call, location)
			if !resolved {
				known = false
				continue
			}
			if matches {
				return true, true
			}
		}
	}
	return false, known
}

func fareItemCoveredCalls(item ctdf.JourneyPlanRouteItem) []*ctdf.JourneyCall {
	start, end, ok := fareItemLegRange(item)
	if !ok {
		return nil
	}
	calls := make([]*ctdf.JourneyCall, 0, end-start+1)
	for origin, destination := range fareLegCalls(item.Journey, start, end) {
		if len(calls) == 0 || calls[len(calls)-1] != origin {
			calls = append(calls, origin)
		}
		calls = append(calls, destination)
	}
	return calls
}

func fareRestrictionAllowedChangesMatch(catalogue *fareCatalogue, segment effectiveFareSegment, allowedLocations []string) (bool, bool) {
	journey := segment.item.Journey
	if journey == nil || len(segment.changeCallIndexes) == 0 {
		return false, false
	}
	for _, index := range segment.changeCallIndexes {
		call := journey.StopCall(index)
		if call == nil {
			return false, false
		}
		locationResolved := false
		locationAllowed := false
		for _, allowedLocation := range allowedLocations {
			matches, resolved := fareJourneyCallMatchesCRS(catalogue, call, allowedLocation)
			if !resolved {
				continue
			}
			locationResolved = true
			if matches {
				locationAllowed = true
				break
			}
		}
		if !locationResolved {
			return false, false
		}
		if !locationAllowed {
			return false, true
		}
	}
	return true, true
}

func fareDateWithinRange(date, from, to time.Time) bool {
	if date.IsZero() {
		return false
	}
	dateOnly := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
	if !from.IsZero() {
		start := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
		if dateOnly.Before(start) {
			return false
		}
	}
	if !to.IsZero() {
		end := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
		if dateOnly.After(end) {
			return false
		}
	}
	return true
}

func fareRailDateBandsMatch(date time.Time, bands []ctdf.FareRailDateBand) bool {
	if len(bands) == 0 {
		return true
	}
	for _, band := range bands {
		from, fromErr := time.Parse("0102", band.FromMonthDay)
		to, toErr := time.Parse("0102", band.ToMonthDay)
		if fromErr != nil || toErr != nil {
			continue
		}
		candidate := time.Date(2000, date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
		from = time.Date(2000, from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
		to = time.Date(2000, to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
		inDateRange := !candidate.Before(from) && !candidate.After(to)
		if from.After(to) {
			inDateRange = !candidate.Before(from) || !candidate.After(to)
		}
		if !inDateRange {
			continue
		}
		if band.Days != "" {
			weekdayIndex := (int(date.Weekday()) + 6) % 7
			if len(band.Days) < 7 || band.Days[weekdayIndex] != 'Y' {
				continue
			}
		}
		return true
	}
	return false
}

func fareJourneyOperatorMatches(segment effectiveFareSegment, codes []string) (bool, bool) {
	operatorRefs := segment.operatorRefs
	if len(operatorRefs) == 0 {
		return false, false
	}
	found := false
	known := true
	for _, operatorRef := range operatorRefs {
		operatorRef = strings.ToUpper(strings.TrimSpace(operatorRef))
		if strings.HasPrefix(operatorRef, "GB-TOC-") {
			operatorCode := strings.TrimPrefix(operatorRef, "GB-TOC-")
			for _, code := range codes {
				if operatorCode == strings.ToUpper(strings.TrimSpace(code)) {
					found = true
				}
			}
			continue
		}
		matchedRef := false
		for _, code := range codes {
			code = strings.ToUpper(strings.TrimSpace(code))
			if code != "" && (operatorRef == code || strings.HasSuffix(operatorRef, ":"+code) || strings.HasSuffix(operatorRef, "-"+code)) {
				found = true
				matchedRef = true
			}
		}
		if !matchedRef {
			known = false
		}
	}
	return found, known
}

func fareTimeRestrictionMatches(catalogue *fareCatalogue, segment effectiveFareSegment, restriction ctdf.FareRailTimeRestriction) (bool, bool) {
	journey := segment.item.Journey
	if journey == nil {
		return false, false
	}
	calls := make([]*ctdf.JourneyCall, 0)
	if restriction.Event == "V" {
		changeIndexes, valid := fareJourneyChangeIndexes(segment)
		if !valid {
			return false, false
		}
		for _, index := range changeIndexes {
			if call := journey.StopCall(index); call != nil {
				calls = append(calls, call)
			}
		}
		if len(calls) == 0 {
			return false, true
		}
	} else if restriction.Event == "A" || restriction.Event == "D" {
		calls = segment.coveredCalls
	} else {
		return false, false
	}
	known := false
	timeApplicable := restriction.LocationCRS == ""
	timeFound := false
	for _, call := range calls {
		if call == nil {
			continue
		}
		if restriction.LocationCRS != "" {
			matches, locationKnown := fareJourneyCallMatchesCRS(catalogue, call, restriction.LocationCRS)
			if !locationKnown {
				continue
			}
			known = true
			if !matches {
				continue
			}
			timeApplicable = true
		} else {
			known = true
		}
		candidates := []time.Time{}
		switch restriction.Event {
		case "A":
			candidates = append(candidates, call.Arrival)
		case "D":
			candidates = append(candidates, call.Departure)
		case "V":
			candidates = append(candidates, call.Arrival, call.Departure)
		}
		hasCandidateTime := false
		for _, candidate := range candidates {
			if candidate.IsZero() {
				continue
			}
			hasCandidateTime = true
			timeFound = true
			match, hasTime := fareClockWithin(candidate, journey.DepartureTimezone, restriction.TimeFrom, restriction.TimeTo)
			if !hasTime {
				return false, false
			}
			if match {
				return true, true
			}
		}
		if restriction.LocationCRS != "" && !hasCandidateTime {
			return false, false
		}
	}
	if timeApplicable && !timeFound {
		return false, false
	}
	return false, known
}

func fareJourneyChangeIndexes(segment effectiveFareSegment) ([]int, bool) {
	journey := segment.item.Journey
	if journey == nil {
		return nil, false
	}
	indexes := segment.changeCallIndexes
	for _, index := range indexes {
		if index < 0 || index >= len(journey.Calls) {
			return nil, false
		}
	}
	return indexes, true
}

func (catalogue *fareCatalogue) callCodes(call *ctdf.JourneyCall) (fareStopCodes, bool) {
	if call == nil || call.StopRef == "" {
		return fareStopCodes{}, false
	}
	if call.Stop != nil {
		return parseFareStopCodes(call.Stop.OtherIdentifiers), true
	}
	codes, found := catalogue.stopCodes[call.StopRef]
	return codes, found
}

func fareJourneyCallMatchesCRS(catalogue *fareCatalogue, call *ctdf.JourneyCall, crs string) (bool, bool) {
	codes, _ := catalogue.callCodes(call)
	if len(codes.crs) == 0 || crs == "" {
		return false, false
	}
	return slices.Contains(codes.crs, strings.ToUpper(strings.TrimSpace(crs))), true
}

func fareJourneyCallMatchesNLC(catalogue *fareCatalogue, call *ctdf.JourneyCall, nlc string) (bool, bool) {
	codes, known := catalogue.callCodes(call)
	if !known || nlc == "" {
		return false, false
	}
	return slices.Contains(codes.nlc, strings.ToUpper(strings.TrimSpace(nlc))), true
}

func fareClockWithin(value time.Time, timezone string, from, to int) (bool, bool) {
	if value.IsZero() {
		return false, false
	}
	if timezone != "" {
		if location, err := time.LoadLocation(timezone); err == nil {
			value = value.In(location)
		}
	}
	minutes := value.Hour()*60 + value.Minute()
	if from <= to {
		return minutes >= from && minutes <= to, true
	}
	return minutes >= from || minutes <= to, true
}

func fareRailTicketConditions(ticket ctdf.FareRailTicket) []string {
	conditions := make([]string, 0, 5)
	if ticket.Validity != nil {
		validity := ticket.Validity
		if validity.OutwardDescription != "" {
			conditions = append(conditions, "Outward validity: "+validity.OutwardDescription)
		} else if validity.OutwardDays > 0 || validity.OutwardMonths > 0 {
			conditions = append(conditions, fmt.Sprintf("Outward validity: %d days and %d months", validity.OutwardDays, validity.OutwardMonths))
		}
		if validity.ReturnDescription != "" {
			conditions = append(conditions, "Return validity: "+validity.ReturnDescription)
		} else if validity.ReturnDays > 0 || validity.ReturnMonths > 0 {
			conditions = append(conditions, fmt.Sprintf("Return validity: %d days and %d months", validity.ReturnDays, validity.ReturnMonths))
		}
		if validity.ReturnAfterDays > 0 || validity.ReturnAfterMonths > 0 || validity.ReturnAfterWeekday != "" {
			conditions = append(conditions, "Return travel is subject to a minimum return period")
		}
		if validity.BreakOutwardAllowed {
			conditions = append(conditions, "Break of journey is permitted")
		} else if validity.Description != "" {
			conditions = append(conditions, "Ticket validity: "+validity.Description)
		}
	}
	switch ticket.Reservation {
	case "O":
		conditions = append(conditions, "Reservation required for the outward journey")
	case "R":
		conditions = append(conditions, "Reservation required for the return journey")
	case "B":
		conditions = append(conditions, "Reservation required for both journeys")
	case "E":
		conditions = append(conditions, "Reservation required for the outward or return journey")
	}
	if ticket.MinimumPassengers > 0 || ticket.MaximumPassengers > 0 {
		switch {
		case ticket.MinimumPassengers > 0 && ticket.MaximumPassengers > 0:
			conditions = append(conditions, fmt.Sprintf("Ticket requires %d to %d passengers", ticket.MinimumPassengers, ticket.MaximumPassengers))
		case ticket.MinimumPassengers > 0:
			conditions = append(conditions, fmt.Sprintf("Ticket requires at least %d passengers", ticket.MinimumPassengers))
		case ticket.MaximumPassengers > 0:
			conditions = append(conditions, fmt.Sprintf("Ticket allows at most %d passengers", ticket.MaximumPassengers))
		}
	}
	if !ticket.LastValidDay.IsZero() && ticket.LastValidDay.Year() < 2999 {
		conditions = append(conditions, "Last valid travel date: "+ticket.LastValidDay.Format("2006-01-02"))
	}
	return conditions
}

func fareRailTicketAllowsPassengerCount(ticket ctdf.FareRailTicket, passengerCount int) bool {
	return passengerCount >= ticket.MinimumPassengers &&
		(ticket.MaximumPassengers == 0 || passengerCount <= ticket.MaximumPassengers)
}

func (segment effectiveFareSegment) oppositeDirection(direction string) bool {
	return segment.inbound && direction == "O" || !segment.inbound && direction == "R"
}
