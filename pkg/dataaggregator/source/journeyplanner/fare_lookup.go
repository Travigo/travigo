package journeyplanner

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/database"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func activeFareVersionHeads(ctx context.Context, schedules []string) (map[string]*ctdf.FareVersionHead, map[string]error) {
	resolved := make(map[string]*ctdf.FareVersionHead)
	failures := make(map[string]error)
	if len(schedules) == 0 {
		return resolved, failures
	}
	active := bson.M{"activeversionid": bson.M{"$exists": true, "$ne": ""}}
	var direct []ctdf.FareVersionHead
	if err := readFareCollection(ctx, "fare_versions", fareFilterAnd(active, bson.M{"datasetid": bson.M{"$in": schedules}}), &direct); err != nil {
		for _, schedule := range schedules {
			failures[schedule] = err
		}
		return resolved, failures
	}
	for i := range direct {
		resolved[direct[i].DatasetID] = &direct[i]
	}
	if len(resolved) == len(schedules) {
		return resolved, failures
	}
	var linked []ctdf.FareVersionHead
	err := readFareCollection(ctx, "fare_versions", fareFilterAnd(active, bson.M{"linkedscheduledatasetid": bson.M{"$exists": true, "$ne": ""}}), &linked)
	for _, schedule := range schedules {
		if resolved[schedule] != nil {
			continue
		}
		if err != nil {
			failures[schedule] = err
			continue
		}
		head, matchErr := resolveLinkedFareHead(schedule, linked)
		if matchErr != nil {
			failures[schedule] = matchErr
			continue
		}
		if head != nil {
			// Both queries may return the same active head.
			for i := range direct {
				if direct[i].DatasetID == head.DatasetID && direct[i].ActiveVersionID == head.ActiveVersionID {
					head = &direct[i]
					break
				}
			}
			resolved[schedule] = head
		}
	}
	return resolved, failures
}

func resolveLinkedFareHead(schedule string, heads []ctdf.FareVersionHead) (*ctdf.FareVersionHead, error) {
	var match *ctdf.FareVersionHead
	for i := range heads {
		candidate := &heads[i]
		matches, err := path.Match(candidate.LinkedScheduleDatasetID, schedule)
		if err != nil {
			return nil, fmt.Errorf("invalid linked schedule pattern %q: %w", candidate.LinkedScheduleDatasetID, err)
		}
		if matches {
			if match != nil {
				return nil, fmt.Errorf("multiple fare catalogues are linked to schedule %s", schedule)
			}
			match = candidate
		}
	}
	return match, nil
}

func readFareRouteNetworks(ctx context.Context, filter bson.M) []ctdf.FareRouteNetwork {
	values := make([]ctdf.FareRouteNetwork, 0)
	if err := readFareCollection(ctx, "fare_route_networks", filter, &values); err != nil {
		return nil
	}
	return values
}

func readFareTransferRules(ctx context.Context, filter bson.M) []ctdf.FareTransferRule {
	values := make([]ctdf.FareTransferRule, 0)
	if err := readFareCollection(ctx, "fare_transfer_rules", filter, &values); err != nil {
		return nil
	}
	return values
}

func readFareEffectiveJoins(ctx context.Context, filter bson.M) []ctdf.FareEffectiveLegJoin {
	values := make([]ctdf.FareEffectiveLegJoin, 0)
	if err := readFareCollection(ctx, "fare_effective_leg_joins", filter, &values); err != nil {
		return nil
	}
	return values
}

func readFareCaps(ctx context.Context, filter bson.M) []ctdf.FareCap {
	cursor, err := database.GetCollection("fare_caps").Find(ctx, filter, options.Find().SetLimit(1))
	if err != nil {
		return nil
	}
	defer cursor.Close(ctx)
	values := make([]ctdf.FareCap, 0, 1)
	if err := cursor.All(ctx, &values); err != nil {
		return nil
	}
	return values
}

func readFareRailStatusDiscounts(ctx context.Context, filter bson.M) []ctdf.FareRailStatusDiscount {
	values := make([]ctdf.FareRailStatusDiscount, 0)
	if err := readFareCollection(ctx, "fare_rail_status_discounts", filter, &values); err != nil {
		return nil
	}
	return values
}

func readFareRailcardMinimumFares(ctx context.Context, filter bson.M) []ctdf.FareRailcardMinimumFare {
	values := make([]ctdf.FareRailcardMinimumFare, 0)
	if err := readFareCollection(ctx, "fare_railcard_minimum_fares", filter, &values); err != nil {
		return nil
	}
	return values
}

func addFareRef(values map[string]bool, ref string) {
	if ref != "" {
		values[ref] = true
	}
}

func sortedFareRefs(values map[string]bool) []string {
	result := make([]string, 0, len(values))
	for ref := range values {
		result = append(result, ref)
	}
	sort.Strings(result)
	return result
}

func fareFilterAnd(base bson.M, clauses ...bson.M) bson.M {
	filter := bson.M{}
	for key, value := range base {
		filter[key] = value
	}
	if len(clauses) > 0 {
		filter["$and"] = clauses
	}
	return filter
}

func fareIdentifierFilter(base bson.M, refs []string) bson.M {
	return fareIdentifierFieldFilter(base, "primaryidentifier", refs)
}

func fareIdentifierFieldFilter(base bson.M, field string, refs []string) bson.M {
	filter := bson.M{}
	for key, value := range base {
		filter[key] = value
	}
	filter[field] = bson.M{"$in": refs}
	return filter
}

// fareRuleEndpointRefs retains each candidate leg's endpoints separately.
// Joined legs and journey-scoped fares can span items, so all candidate origins
// and destinations remain eligible; intermediate calls are still loaded for
// via and restriction checks but do not expand the rule query.
func fareRuleEndpointRefs(items []ctdf.JourneyPlanRouteItem, locations map[string]ctdf.FareLocation) (map[string]bool, map[string]bool) {
	origins := map[string]bool{}
	destinations := map[string]bool{}
	seenOrigins, seenDestinations := map[[2]string]bool{}, map[[2]string]bool{}
	for _, item := range items {
		origin, destination, _, _, ok := fareItemEndpointCalls(item)
		if !ok {
			continue
		}
		from := [2]string{origin.StopRef, fareItemLocationRef(item, true)}
		to := [2]string{destination.StopRef, fareItemLocationRef(item, false)}
		if !seenOrigins[from] {
			addFareEndpointRefs(origins, from[0], from[1], locations)
			seenOrigins[from] = true
		}
		if !seenDestinations[to] {
			addFareEndpointRefs(destinations, to[0], to[1], locations)
			seenDestinations[to] = true
		}
	}
	return origins, destinations
}

func addFareEndpointRefs(refs map[string]bool, stopRef, journeyLocationRef string, locations map[string]ctdf.FareLocation) {
	addFareRef(refs, stopRef)
	addFareRef(refs, journeyLocationRef)
	addFareRef(refs, locations[journeyLocationRef].ParentRef)
	if stage := journeyFareStageNumber(journeyLocationRef); stage != "" {
		for parent := range stageParents(stage, stopRef, locations) {
			addFareRef(refs, parent)
		}
	}
	for ref, location := range locations {
		if slices.Contains(location.StopRefs, stopRef) {
			addFareRef(refs, ref)
		}
	}
}

func fareRuleEndpointMatch(refs map[string]bool) bson.M {
	// A single $in on each endpoint lets MongoDB bound both parts of the
	// compound index. Empty and missing strings are wildcards. MongoDB also
	// matches missing fields with null, so exclude explicitly stored nulls.
	values := bson.A{nil, ""}
	for _, ref := range sortedFareRefs(refs) {
		values = append(values, ref)
	}
	return bson.M{"$in": values, "$not": bson.M{"$type": "null"}}
}

func fareRefFieldMatch(field string, refs []string) bson.M {
	clauses := bson.A{bson.M{field: bson.M{"$exists": false}}}
	if len(refs) > 0 {
		clauses = append(clauses, bson.M{field: bson.M{"$in": refs}})
	}
	return bson.M{"$or": clauses}
}

func fareEmptyRefField(field string) bson.M {
	return fareRefFieldMatch(field, []string{""})
}

func fareLocationLookupFilter(base bson.M, refs, stopRefs, stageNumbers []string) bson.M {
	clauses := make(bson.A, 0, 3)
	if len(refs) > 0 {
		clauses = append(clauses, bson.M{"primaryidentifier": bson.M{"$in": refs}})
	}
	if len(stopRefs) > 0 {
		clauses = append(clauses, bson.M{"stoprefs": bson.M{"$in": stopRefs}})
	}
	if len(stageNumbers) > 0 {
		clauses = append(clauses, bson.M{"$and": bson.A{
			bson.M{"type": ctdf.FareLocationTypeStage},
			bson.M{"$or": bson.A{bson.M{"sourceidentifier": bson.M{"$in": stageNumbers}}, bson.M{"stagenumber": bson.M{"$in": stageNumbers}}}},
		}})
	}
	if len(clauses) == 0 {
		clauses = append(clauses, bson.M{"primaryidentifier": bson.M{"$in": []string{}}})
	}
	return fareFilterAnd(base, bson.M{"$or": clauses})
}

func loadFareLocationParents(ctx context.Context, versionFilter bson.M, locations map[string]ctdf.FareLocation) bool {
	for depth := 0; depth < 16; depth++ {
		missing := map[string]bool{}
		for _, location := range locations {
			if location.ParentRef != "" {
				if _, exists := locations[location.ParentRef]; !exists {
					missing[location.ParentRef] = true
				}
			}
		}
		if len(missing) == 0 {
			return true
		}
		parents := readFareLocations(ctx, fareIdentifierFilter(versionFilter, sortedFareRefs(missing)))
		if parents == nil {
			return false
		}
		for ref, location := range parents {
			locations[ref] = location
		}
		// Missing parent IDs should not cause an unbounded retry when the
		// catalogue contains a broken reference.
		for ref := range missing {
			if _, exists := locations[ref]; !exists {
				locations[ref] = ctdf.FareLocation{}
			}
		}
	}
	return true
}

func fareRiderFilter(base bson.M, refs []string, requested string) bson.M {
	clauses := bson.A{bson.M{"isdefault": true}, bson.M{"usertype": "railcard"}, bson.M{"usertype": "discount_card"}}
	if len(refs) > 0 {
		clauses = append(clauses, bson.M{"primaryidentifier": bson.M{"$in": refs}})
	}
	if requested = strings.TrimSpace(requested); requested != "" {
		pattern := "^" + regexp.QuoteMeta(requested) + "$"
		clauses = append(clauses, bson.M{"$or": bson.A{
			bson.M{"primaryidentifier": bson.M{"$regex": pattern, "$options": "i"}},
			bson.M{"sourceidentifier": bson.M{"$regex": pattern, "$options": "i"}},
			bson.M{"name": bson.M{"$regex": pattern, "$options": "i"}},
		}})
	}
	return fareFilterAnd(base, bson.M{"$or": clauses})
}

func fareMediaFilter(base bson.M, refs []string, requested string) bson.M {
	clauses := bson.A{}
	if len(refs) > 0 {
		clauses = append(clauses, bson.M{"primaryidentifier": bson.M{"$in": refs}})
	}
	if requested = strings.TrimSpace(requested); requested != "" {
		pattern := "^" + regexp.QuoteMeta(requested) + "$"
		clauses = append(clauses, bson.M{"$or": bson.A{
			bson.M{"primaryidentifier": bson.M{"$regex": pattern, "$options": "i"}},
			bson.M{"sourceidentifier": bson.M{"$regex": pattern, "$options": "i"}},
			bson.M{"name": bson.M{"$regex": pattern, "$options": "i"}},
			bson.M{"type": bson.M{"$regex": pattern, "$options": "i"}},
		}})
	}
	if len(clauses) == 0 {
		clauses = append(clauses, bson.M{"primaryidentifier": bson.M{"$in": []string{}}})
	}
	return fareFilterAnd(base, bson.M{"$or": clauses})
}

func fareTransferFilter(base bson.M, legGroupRefs []string) bson.M {
	refs := append([]string{""}, legGroupRefs...)
	return fareFilterAnd(base, bson.M{"$or": bson.A{
		fareRefFieldMatch("fromleggroupref", refs),
		fareRefFieldMatch("toleggroupref", refs),
	}})
}

func fareEffectiveJoinFilter(base bson.M, stopRefs, networkRefs []string) bson.M {
	clauses := bson.A{bson.M{"$and": bson.A{
		fareEmptyRefField("fromnetworkref"), fareEmptyRefField("tonetworkref"),
		fareEmptyRefField("fromstopref"), fareEmptyRefField("tostopref"),
	}}}
	if len(stopRefs) > 0 {
		clauses = append(clauses, bson.M{
			"fromstopref": bson.M{"$in": stopRefs}, "tostopref": bson.M{"$in": stopRefs},
		})
	}
	if len(networkRefs) > 0 {
		clauses = append(clauses, bson.M{
			"fromnetworkref": bson.M{"$in": networkRefs}, "tonetworkref": bson.M{"$in": networkRefs},
		})
	}
	return fareFilterAnd(base, bson.M{"$or": clauses})
}

func readFareLocations(ctx context.Context, filter bson.M) map[string]ctdf.FareLocation {
	var values []ctdf.FareLocation
	if err := readFareCollection(ctx, "fare_locations", filter, &values); err != nil {
		return nil
	}
	result := make(map[string]ctdf.FareLocation, len(values))
	for _, value := range values {
		result[value.PrimaryIdentifier] = value
	}
	return result
}

func readFareProducts(ctx context.Context, filter bson.M) map[string]ctdf.FareProduct {
	var values []ctdf.FareProduct
	if err := readFareCollection(ctx, "fare_products", filter, &values); err != nil {
		return nil
	}
	result := make(map[string]ctdf.FareProduct, len(values))
	for _, value := range values {
		result[value.PrimaryIdentifier] = value
	}
	return result
}

func readFareRiders(ctx context.Context, filter bson.M) map[string]ctdf.FareRiderCategory {
	var values []ctdf.FareRiderCategory
	if err := readFareCollection(ctx, "fare_rider_categories", filter, &values); err != nil {
		return nil
	}
	result := make(map[string]ctdf.FareRiderCategory, len(values))
	for _, value := range values {
		result[value.PrimaryIdentifier] = value
	}
	return result
}

func readFareMedia(ctx context.Context, filter bson.M) map[string]ctdf.FareMedia {
	var values []ctdf.FareMedia
	if err := readFareCollection(ctx, "fare_media", filter, &values); err != nil {
		return nil
	}
	result := make(map[string]ctdf.FareMedia, len(values))
	for _, value := range values {
		result[value.PrimaryIdentifier] = value
	}
	return result
}

func readFareOffers(ctx context.Context, filter bson.M) map[string]ctdf.FareOffer {
	var values []ctdf.FareOffer
	if err := readFareCollection(ctx, "fare_offers", filter, &values); err != nil {
		return nil
	}
	result := make(map[string]ctdf.FareOffer, len(values))
	for _, value := range values {
		result[value.PrimaryIdentifier] = value
	}
	return result
}

func readFareTimeframes(ctx context.Context, filter bson.M) []ctdf.FareTimeframe {
	values := make([]ctdf.FareTimeframe, 0)
	if err := readFareCollection(ctx, "fare_timeframes", filter, &values); err != nil {
		return nil
	}
	return values
}

type fareStopCodes struct{ crs, nlc []string }

func readFareStopIdentifiers(ctx context.Context, stopRefs []string, aliases map[string]string) (map[string]string, map[string]fareStopCodes) {
	timezones := make(map[string]string, len(stopRefs))
	codes := make(map[string]fareStopCodes, len(stopRefs))
	if len(stopRefs) == 0 {
		return timezones, codes
	}
	var stops []ctdf.Stop
	cursor, err := database.GetCollection("stops").Find(ctx,
		bson.M{"primaryidentifier": bson.M{"$in": stopRefs}},
		options.Find().SetProjection(bson.M{"primaryidentifier": 1, "timezone": 1, "otheridentifiers": 1, "associations": 1}),
	)
	if err != nil {
		return timezones, codes
	}
	if err := cursor.All(ctx, &stops); err != nil {
		_ = cursor.Close(ctx)
		return timezones, codes
	}
	_ = cursor.Close(ctx)
	groupIDs := map[string]bool{}
	for _, stop := range stops {
		if stop.Timezone != "" {
			timezones[stop.PrimaryIdentifier] = stop.Timezone
		}
		codes[stop.PrimaryIdentifier] = parseFareStopCodes(stop.OtherIdentifiers)
		for _, id := range stop.OtherIdentifiers {
			if id != stop.PrimaryIdentifier && strings.HasPrefix(id, "tmr-stop-") {
				aliases[id] = stop.PrimaryIdentifier
			}
		}
		for _, association := range stop.Associations {
			if association != nil && (association.Type == "" || association.Type == "stop_group") {
				addFareRef(groupIDs, association.AssociatedIdentifier)
			}
		}
	}
	if len(groupIDs) == 0 {
		return timezones, codes
	}
	parentCursor, err := database.GetCollection("stops").Find(ctx,
		bson.M{"associations.associatedidentifier": bson.M{"$in": sortedFareRefs(groupIDs)}},
		options.Find().SetProjection(bson.M{"primaryidentifier": 1, "locationtype": 1, "timezone": 1, "associations": 1}),
	)
	if err != nil {
		return timezones, codes
	}
	var parents []ctdf.Stop
	if err := parentCursor.All(ctx, &parents); err != nil {
		_ = parentCursor.Close(ctx)
		return timezones, codes
	}
	_ = parentCursor.Close(ctx)
	groupTimezones := map[string]string{}
	groupHasStation := map[string]bool{}
	for _, parent := range parents {
		if parent.Timezone == "" {
			continue
		}
		station := parent.LocationType == "1" || strings.EqualFold(parent.LocationType, "station")
		for _, association := range parent.Associations {
			if association == nil || (association.Type != "" && association.Type != "stop_group") || !groupIDs[association.AssociatedIdentifier] {
				continue
			}
			group := association.AssociatedIdentifier
			if _, exists := groupTimezones[group]; !exists || (station && !groupHasStation[group]) {
				groupTimezones[group] = parent.Timezone
				groupHasStation[group] = station
			}
		}
	}
	for _, stop := range stops {
		if timezones[stop.PrimaryIdentifier] != "" {
			continue
		}
		for _, association := range stop.Associations {
			if association == nil || (association.Type != "" && association.Type != "stop_group") {
				continue
			}
			if timezone := groupTimezones[association.AssociatedIdentifier]; timezone != "" {
				timezones[stop.PrimaryIdentifier] = timezone
				break
			}
		}
	}
	return timezones, codes
}

func parseFareStopCodes(identifiers []string) fareStopCodes {
	var codes fareStopCodes
	for _, value := range identifiers {
		id := strings.ToUpper(strings.TrimSpace(value))
		if code, ok := strings.CutPrefix(id, "GB-NLC-"); ok {
			codes.nlc = append(codes.nlc, code)
		}
		separator := strings.LastIndexByte(id, ':')
		if separator >= 0 {
			codes.nlc = append(codes.nlc, id[separator+1:])
		}
		if code, ok := strings.CutPrefix(id, "GB-CRS-"); ok {
			codes.crs = append(codes.crs, code)
		} else if separator >= 0 {
			code := strings.TrimSpace(id[separator+1:])
			if len(code) == 3 && strings.Trim(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
				codes.crs = append(codes.crs, code)
			}
		}
	}
	return codes
}

// Resolve only definitions used by the requested endpoints. Share the
// immutable slices across matching rules, including reverse journeys.
func resolveRailConditions(rules []ctdf.FareLegRule, sets []ctdf.FareRailConditionSet) bool {
	byID := make(map[string]*ctdf.FareRailConditions, len(sets))
	for i := range sets {
		if sets[i].Validate() != nil {
			return false
		}
		byID[sets[i].PrimaryIdentifier] = &sets[i].Conditions
	}
	for _, rule := range rules {
		c := rule.RailConditions
		if c == nil {
			continue
		}
		for _, ref := range c.SharedRefs {
			part := byID[ref]
			if part == nil {
				return false
			}
			if part.Route != nil {
				c.Route = part.Route
			}
			if len(part.Restrictions) > 0 {
				c.Restrictions = part.Restrictions
			}
			if len(part.TicketCalendars) > 0 {
				c.TicketCalendars = part.TicketCalendars
			}
			if len(part.AdvancePurchase) > 0 {
				c.AdvancePurchase = part.AdvancePurchase
			}
			if len(part.TOCSpecificTickets) > 0 {
				c.TOCSpecificTickets = part.TOCSpecificTickets
			}
		}
		c.SharedRefs = nil
	}
	return true
}

func readFareCollection(ctx context.Context, collection string, filter bson.M, output any) error {
	cursor, err := database.GetCollection(collection).Find(ctx, filter)
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	return cursor.All(ctx, output)
}
