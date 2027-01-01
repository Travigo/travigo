package routes

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/preview"
	"github.com/travigo/travigo/pkg/realtime/journeyperformance"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func stamp(t time.Time) string { return "As of " + t.Format("2 Jan 2006 · 15:04 MST") }
func platform(s string) string {
	if s == "" {
		return ""
	}
	return "Platform " + s
}
func stopName(s *ctdf.Stop, fallback string) string {
	if s != nil && s.PrimaryName != "" {
		return s.PrimaryName
	}
	return fallback
}
func publicCard(c *fiber.Ctx, kind, id string, q url.Values, now time.Time) (preview.Card, time.Duration) {
	ctx := c.UserContext()
	var card preview.Card
	switch kind {
	case "journeys":
		j, err := dataaggregator.Lookup[*ctdf.Journey](query.Journey{Context: ctx, PrimaryIdentifier: id})
		if err != nil || j == nil {
			break
		}
		loc := j.ScheduleLocation(time.UTC)
		day := ctdf.DateOf(now.In(loc)).Midnight(loc)
		if q.Has("date") {
			d, e := ctdf.ParseServiceDate(q.Get("date"))
			if e != nil {
				break
			}
			day = d.Midnight(loc)
		}
		if q.Has("alert") {
			refs := []string{id, "DAYINSTANCEOF:" + day.Format(time.DateOnly) + ":" + id}
			card := alertCard(ctx, q.Get("alert"), refs, j.DestinationDisplay, now.In(loc), nil)
			if card.Title != "" && j.ServiceRef != "" {
				if svc := loadServicesByReferences(ctx, map[string]struct{}{j.ServiceRef: {}})[j.ServiceRef]; svc != nil {
					card.Service, card.Colour = svc.ServiceName, svc.BrandColour
				}
			}
			return card, time.Minute
		}
		rt, _ := realtimestore.FindCurrentForJourneyOn(ctx, j.PrimaryIdentifier, day)
		if rt != nil && q.Has("date") && rt.JourneyRunDate.IsZero() {
			rt = nil
		}
		if rt != nil && !rt.JourneyRunDate.IsZero() {
			if q.Has("date") && rt.JourneyRunDate.String() != q.Get("date") {
				rt = nil
			} else {
				day = rt.JourneyRunDate.Midnight(loc)
			}
		}
		if j.Availability == nil || !j.Availability.MatchDate(day) || rt.SuppressesBoardAt(day) {
			return preview.Card{}, 0
		}
		cancelled, err := ctdf.ActiveJourneyCancellationAlertIDs(ctx, []string{j.PrimaryIdentifier}, day, now)
		if err != nil {
			return preview.Card{}, 0
		}
		_, cancelledByAlert := cancelled[j.PrimaryIdentifier]
		detail := *j
		detail.Calls = append([]ctdf.JourneyCall(nil), j.Calls...)
		if j.OtherIdentifiers["TrainUID"] != "" {
			applyRailRouteAmendment(c, &detail, day)
		}
		if detail.Service == nil && detail.ServiceRef != "" {
			detail.Service = loadServicesByReferences(ctx, map[string]struct{}{detail.ServiceRef: {}})[detail.ServiceRef]
		}
		if detail.Operator == nil && detail.OperatorRef != "" {
			detail.Operator = loadOperatorsByReferences(ctx, map[string]struct{}{detail.OperatorRef: {}})[detail.OperatorRef]
		}
		hydrateJourneyStops(ctx, &detail)
		applyJourneyServiceStopNameOverrides(&detail)
		card, ttl := journeyCard(&detail, rt, day, q, now.In(loc), cancelledByAlert)
		// An undated URL can resolve to another run tomorrow.
		if !q.Has("date") {
			ttl = min(ttl, time.Minute)
		}
		return card, ttl
	case "stops":
		s, err := dataaggregator.Lookup[*ctdf.Stop](query.Stop{Context: ctx, Identifier: id})
		if err != nil || s == nil {
			break
		}
		if q.Has("alert") {
			refs := []string{id}
			services, _ := dataaggregator.Lookup[[]*ctdf.Service](query.ServicesByStop{Context: ctx, Stop: s})
			for _, svc := range services {
				refs = append(refs, svc.PrimaryIdentifier)
			}
			return alertCard(ctx, q.Get("alert"), refs, s.PrimaryName, now, services), time.Minute
		}
		return boardCard(ctx, s, q, now), 30 * time.Second
	case "planner":
		return plannerCard(ctx, q, now), time.Minute
	case "services":
		svc, err := dataaggregator.Lookup[*ctdf.Service](query.Service{Context: ctx, PrimaryIdentifier: id})
		if err != nil || svc == nil {
			break
		}
		card = preview.Card{Kind: "Service", Mark: cmp.Or(preview.OperatorMark(svc.OperatorRef), preview.NetworkMark(svc.BrandIcon)), Mode: string(svc.TransportType), Title: svc.ServiceName, Subtitle: svc.Description, Colour: svc.BrandColour}
		if svc.OperatorRef != "" {
			if op, _ := dataaggregator.Lookup[*ctdf.Operator](query.Operator{Context: ctx, AnyIdentifier: svc.OperatorRef}); op != nil {
				card.Subtitle = op.PrimaryName
				card.Mark = cmp.Or(preview.OperatorMark(op.PrimaryIdentifier), card.Mark)
			}
		}
		// Use a representative working for services without published route endpoints.
		var j ctdf.Journey
		if database.GetCollection("journeys").FindOne(ctx, bson.M{"serviceref": svc.PrimaryIdentifier}, options.FindOne().SetProjection(bson.M{"calls.stopref": 1, "calls.end": 1, "origindisplay": 1, "destinationdisplay": 1})).Decode(&j) == nil && len(j.Calls) > 1 {
			refs := map[string]struct{}{j.Calls[0].StopRef: {}, j.Calls[len(j.Calls)-1].StopRef: {}}
			stops := loadStopsByReferences(ctx, refs, bson.M{"primaryidentifier": 1, "primaryname": 1, "otheridentifiers": 1})
			card.Rows = []preview.Row{{Label: "From", Text: stopName(stops[j.Calls[0].StopRef], j.OriginDisplay)}, {Label: "To", Text: stopName(stops[j.Calls[len(j.Calls)-1].StopRef], j.DestinationDisplay)}}
			card.Stamp = "Example route · Stops may vary"
		} else {
			for _, r := range svc.Routes {
				card.Rows = append(card.Rows, preview.Row{Text: r.Origin + " → " + r.Destination})
				if len(card.Rows) == 3 {
					break
				}
			}
		}
	case "operator_groups":
		group, err := dataaggregator.Lookup[*ctdf.OperatorGroup](query.OperatorGroup{Context: ctx, Identifier: id})
		if err != nil || group == nil || group.GetOperatorsContext(ctx) != nil {
			break
		}
		card = preview.Card{Kind: "Operator group", Title: group.Name, Subtitle: fmt.Sprintf("%d operators", len(group.Operators))}
		for _, op := range group.Operators {
			card.Rows = append(card.Rows, preview.Row{Text: op.PrimaryName})
			if len(card.Rows) == 3 {
				break
			}
		}
	case "operators":
		op, err := dataaggregator.Lookup[*ctdf.Operator](query.Operator{Context: ctx, AnyIdentifier: id})
		if err != nil || op == nil {
			break
		}
		card = operatorPreview(op)
		filter := bson.M{"operatorref": bson.M{"$in": append([]string{op.PrimaryIdentifier}, op.OtherIdentifiers...)}}
		services := database.GetCollection("services")
		if count, err := services.CountDocuments(ctx, filter); err == nil {
			card.Stamp = fmt.Sprintf("%d services", count)
		}
		cur, err := services.Find(ctx, filter, options.Find().SetLimit(3).SetProjection(bson.M{"primaryidentifier": 1, "servicename": 1, "description": 1, "brandcolour": 1}))
		if err == nil {
			defer cur.Close(ctx)
			for cur.Next(ctx) {
				var s ctdf.Service
				if cur.Decode(&s) == nil {
					card.Rows = append(card.Rows, preview.Row{Service: s.ServiceName, Colour: s.BrandColour, Text: s.Description})
				}
			}
		}
	}
	return card, 24 * time.Hour
}

func operatorPreview(op *ctdf.Operator) preview.Card {
	return preview.Card{Kind: "Operator", Mark: preview.OperatorMark(append([]string{op.PrimaryIdentifier}, op.OtherIdentifiers...)...), Title: op.PrimaryName, Subtitle: string(op.TransportType)}
}

// Match the WebUI's selectedStops. Boards supply one endpoint, history
// supplies occurrence indexes, and planner links can supply both.
func previewLeg(j *ctdf.Journey, q url.Values) (int, int) {
	if schedule := q.Get("schedule"); schedule != "" && schedule != journeyperformance.ScheduleFingerprint(j) {
		return -1, -1
	}
	endpoint := func(ref, index string, start int, activity ctdf.JourneyPathItemActivity) int {
		idx, err := strconv.Atoi(index)
		fallback := -1
		for i, call := range j.StopCalls() {
			if i < start {
				continue
			}
			if ref != "" && call.StopRef != ref && (call.Stop == nil || call.Stop.PrimaryIdentifier != ref) {
				continue
			}
			if err == nil && idx == i {
				if call.Allows(activity) {
					return i
				}
				return -1
			}
			if ref != "" {
				if fallback < 0 {
					fallback = i
				}
			} else if index == "" && call.Allows(activity) {
				fallback = i
				if activity == ctdf.JourneyPathItemActivityPickup {
					break
				}
			}
		}
		if fallback >= 0 && j.StopCall(fallback).Allows(activity) {
			return fallback
		}
		return -1
	}
	first := endpoint(q.Get("from"), q.Get("board"), 0, ctdf.JourneyPathItemActivityPickup)
	return first, endpoint(q.Get("to"), q.Get("alight"), first+1, ctdf.JourneyPathItemActivitySetdown)
}

// Keep the source timestamp and maximum age aligned with liveInfo in trip.mjs.
func previewFreshness(rt *ctdf.RealtimeJourney, now time.Time) (time.Time, bool) {
	updated := rt.ModificationDateTime
	timeout := 5
	switch rt.Reliability {
	case ctdf.RealtimeJourneyReliabilityLocationWithTrack, ctdf.RealtimeJourneyReliabilityLocationWithoutTrack:
		if rt.VehicleLocationObservedAt == nil {
			return time.Time{}, false
		}
		updated = *rt.VehicleLocationObservedAt
	case ctdf.RealtimeJourneyReliabilityExternalProvided:
		timeout = min(240, rt.TimeoutDurationMinutes)
		if timeout <= 0 {
			timeout = 10
		}
	}
	age := now.Sub(updated)
	return updated, age >= -time.Minute && age < time.Duration(timeout)*time.Minute
}

func journeyCard(j *ctdf.Journey, rt *ctdf.RealtimeJourney, day time.Time, q url.Values, now time.Time, cancelledByAlert bool) (preview.Card, time.Duration) {
	first, last := previewLeg(j, q)
	if first < 0 || last <= first {
		return preview.Card{}, 0
	}
	from, to := j.StopCall(first), j.StopCall(last)
	origin, dest := stopName(from.Stop, ""), stopName(to.Stop, "")
	if first == 0 {
		origin = cmp.Or(origin, j.OriginDisplay)
	}
	if last == j.LegCount() {
		dest = cmp.Or(dest, j.DestinationDisplay)
	}
	if origin == "" || dest == "" {
		return preview.Card{}, 0
	}
	var dep, arr time.Time
	i := 0
	for d, t := range ctdf.ScheduledLegTimesOnServiceDate(j, day) {
		if i == first {
			dep = d
		}
		if i == last-1 {
			arr = t
			break
		}
		i++
	}
	if dep.IsZero() || arr.IsZero() {
		return preview.Card{}, 0
	}
	scheduledDep := dep
	card := preview.Card{Kind: "Journey", Stamp: stamp(now)}
	if j.Service != nil {
		card.Mode, card.Service = string(j.Service.TransportType), j.Service.ServiceName
		card.Colour = j.Service.BrandColour
		card.Mark = cmp.Or(preview.OperatorMark(j.OperatorRef, j.Service.OperatorRef), preview.NetworkMark(j.Service.BrandIcon))
	}
	if j.Operator != nil {
		card.Operator = j.Operator.PrimaryName
		card.Mark = cmp.Or(preview.OperatorMark(j.Operator.PrimaryIdentifier), card.Mark)
	}

	freshArrival := false
	status, where, plat := "Scheduled", "", from.Platform
	ttl := time.Minute
	start, end := rt.RealtimeStop(from.StopRef, first), rt.RealtimeStop(to.StopRef, last)
	if cancelledByAlert || rt != nil && rt.Cancelled || start != nil && start.IsDepartureCancelled() || end != nil && end.IsArrivalCancelled() {
		status, plat = "Cancelled", ""
	} else if rt != nil {
		updated, fresh := previewFreshness(rt, now)
		if !updated.IsZero() && !updated.After(now.Add(time.Minute)) {
			card.Stamp = "Updated " + updated.In(day.Location()).Format("2 Jan 2006 · 15:04 MST")
		}
		if !fresh {
			status = "Timetable only"
		}
		if start != nil && (fresh || start.TimeType == ctdf.RealtimeJourneyStopTimeHistorical) {
			plat = cmp.Or(start.Platform, plat)
			if !start.DepartureTime.IsZero() {
				dep = start.DepartureTime.In(day.Location())
				if start.TimeType == ctdf.RealtimeJourneyStopTimeHistorical {
					status = "Departed"
				} else {
					status = "Expected departure"
				}
			}
		}
		if fresh && rt.ActivelyTracked && rt.Offset >= time.Minute {
			status = fmt.Sprintf("%d min late", int(rt.Offset.Minutes()))
		}
		if end != nil && !end.ArrivalTime.IsZero() {
			if end.TimeType == ctdf.RealtimeJourneyStopTimeHistorical {
				arr = end.ArrivalTime.In(day.Location())
				status = "Arrived"
			} else if fresh {
				freshArrival = true
				expected := end.ArrivalTime.In(day.Location())
				delay := int(expected.Sub(arr).Minutes())
				arr = expected
				status = "Expected on time"
				if delay > 0 {
					status = fmt.Sprintf("%d min late", delay)
				} else if delay < 0 {
					status = fmt.Sprintf("%d min early", -delay)
				}
			}
		}
		if fresh && rt.ActivelyTracked && status != "Arrived" {
			if n := rt.NextStopIndex; n > first && n <= last && rt.NextStopRef != "" && j.StopCall(n).StopRef == rt.NextStopRef {
				next := rt.RealtimeStop(rt.NextStopRef, n)
				if next == nil || !next.Cancelled {
					if name := stopName(j.StopCall(n).Stop, ""); name != "" {
						where = "Next · " + name
					}
					card.Progress = float64(n-first-1) / float64(last-first)
					card.ShowProgress = true
				}
			}

		}
		if fresh {
			rail := rt.DetailedRailInformation
			if len(rail.Formations) > 1 {
				card.Subtitle += " · Formation changes"
			} else {
				cars := 0
				for _, train := range rail.Trains {
					for _, car := range train.Carriages {
						if car.CountsTowardsTrainLength() {
							cars++
						}
					}
				}
				if cars > 0 {
					card.Subtitle += fmt.Sprintf(" · %d carriages", cars)
				}
			}
		}
	} else if dep.Sub(now) > time.Hour {
		ttl = time.Hour
	} else if arr.Before(now.Add(-time.Hour)) {
		ttl = 24 * time.Hour
		card.Stamp = "Scheduled times · " + dep.Format("2 Jan 2006")
	}
	card.Subtitle = dep.Format("Mon 2 Jan") + card.Subtitle
	card.Title = dep.Format("15:04") + " " + origin + " → " + dest
	if !dep.Equal(scheduledDep) {
		card.Subtitle += " · Scheduled " + scheduledDep.Format("15:04")
	}
	if arr.After(dep) && status != "Cancelled" {
		card.Subtitle += fmt.Sprintf(" · %d min", int(arr.Sub(dep).Minutes()))
	}
	card.LiveUpdates = status != "Arrived" && arr.After(now)
	card.Summary = journeySummary(card, status, plat, dep, arr, freshArrival)
	card.Rows = []preview.Row{{Label: dep.Format("15:04"), Text: origin, Detail: platform(plat)}, {Label: "Status", Text: status, Detail: where}, {Label: arr.Format("15:04"), Text: dest}}
	return card, ttl
}

func journeySummary(card preview.Card, status, plat string, dep, arr time.Time, predicted bool) string {
	subject := "This service"
	if name := cmp.Or(card.Service, card.Operator); name != "" {
		subject = "The " + name + " service"
		if card.Service != "" && card.Operator != "" && !strings.EqualFold(card.Service, card.Operator) {
			subject = "The " + card.Operator + " " + card.Service + " service"
		}
	}
	if status == "Cancelled" {
		return subject + " on " + dep.Format("Mon 2 Jan") + " has been cancelled."
	}
	if plat != "" {
		subject += " from platform " + plat
	}
	when := arr.Format("15:04 on Mon 2 Jan")
	switch {
	case status == "Arrived":
		return subject + " arrived at " + when + "."
	case status == "Expected on time":
		return subject + " is due to arrive on time at " + when + "."
	case predicted:
		return subject + " is expected to arrive at " + when + ", " + status + "."
	case strings.HasSuffix(status, " late"):
		return subject + " is running " + status + "."
	case status == "Departed":
		return subject + " has departed. Scheduled arrival is " + when + "."
	default:
		return subject + " is scheduled to arrive at " + when + "."
	}
}

func boardCard(ctx context.Context, s *ctdf.Stop, q url.Values, now time.Time) preview.Card {
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return preview.Card{}
	}
	start := now
	if q.Has("datetime") {
		start, err = time.Parse(time.RFC3339, q.Get("datetime"))
		if err != nil {
			return preview.Card{}
		}
	}
	typ, label := ctdf.BoardTypeDeparture, "Departures"
	if q.Get("board") == "arrivals" {
		typ, label = ctdf.BoardTypeArrival, "Arrivals"
	}
	board, err := dataaggregator.Lookup[[]*ctdf.DepartureBoard](query.DepartureBoard{Context: ctx, Stop: s, Type: typ, Count: 3, StartDateTime: start.In(loc)})
	if err != nil {
		return preview.Card{}
	}
	sort.SliceStable(board, func(i, j int) bool { return board[i].Time.Before(board[j].Time) })
	board = board[:min(3, len(board))]
	resolveDepartureBoardDestinationDisplays(ctx, board)
	return boardPreview(label, s.PrimaryName, board, start, now, loc)
}

func boardPreview(label, name string, board []*ctdf.DepartureBoard, start, now time.Time, loc *time.Location) preview.Card {
	if len(board) > 0 {
		start = board[0].Time
	}
	day := start.In(loc).Format("Mon 2 Jan 2006")
	card := preview.Card{Kind: label, LiveUpdates: true, Title: name, Subtitle: label + " · " + day, Stamp: stamp(now.In(loc))}
	for i, item := range board {
		t := item.Time.In(loc)
		row := preview.Row{Label: t.Format("15:04"), Text: item.DestinationDisplay, Detail: platform(item.Platform)}
		if t.Format("Mon 2 Jan 2006") != day {
			row.Day = t.Format("Mon 2 Jan")
		}
		if item.Type == ctdf.DepartureBoardRecordTypeCancelled {
			row.Detail = "Cancelled"
		} else if item.Delayed {
			row.Detail = "Delayed"
		}
		mark := ""
		if item.Journey != nil && item.Journey.Service != nil {
			svc := item.Journey.Service
			mark = preview.NetworkMark(svc.BrandIcon)
			row.Service, row.Colour = svc.ServiceName, svc.BrandColour
		}
		if i == 0 {
			card.Mark = mark
		} else if card.Mark != mark {
			card.Mark = ""
		}
		card.Rows = append(card.Rows, row)
	}
	if len(board) == 0 {
		card.Rows = []preview.Row{{Text: "No " + strings.ToLower(label) + " found"}}
	}
	return card
}

func alertCard(ctx context.Context, id string, refs []string, name string, now time.Time, services []*ctdf.Service) preview.Card {
	alerts, _ := dataaggregator.Lookup[[]*ctdf.ServiceAlert](query.ServiceAlertsForMatchingIdentifiers{Context: ctx, MatchingIdentifiers: refs})
	for _, a := range filterIdenticalServiceAlerts(alerts) {
		if a.PrimaryIdentifier != id {
			continue
		}
		card := preview.Card{Kind: "Service update", LiveUpdates: true, Title: cmp.Or(a.Title, "Service update"), Subtitle: name, Body: a.Text, Stamp: stamp(now)}
		switch a.AlertType {
		case ctdf.ServiceAlertTypeInformation, ctdf.ServiceAlertTypePlanned:
			card.Tone = "info"
		case ctdf.ServiceAlertTypeStopClosed, ctdf.ServiceAlertTypeServiceSuspended, ctdf.ServiceAlertTypeSevereDelays, ctdf.ServiceAlertTypeJourneyCancelled:
			card.Tone = "severe"
		}
		var affected []string
		for _, service := range services {
			if service != nil && service.ServiceName != "" && slices.Contains(a.MatchedIdentifiers, service.PrimaryIdentifier) && !slices.Contains(affected, service.ServiceName) {
				if len(affected) == 0 {
					card.Colour = service.BrandColour
				}
				affected = append(affected, service.ServiceName)
			}
			if len(affected) == 4 {
				break
			}
		}
		card.Service = strings.Join(affected, ", ")
		return card
	}
	return preview.Card{}
}

func plannerCard(ctx context.Context, q url.Values, now time.Time) preview.Card {
	from, e := dataaggregator.Lookup[*ctdf.Stop](query.Stop{Context: ctx, Identifier: q.Get("origin")})
	if e != nil || from == nil {
		return preview.Card{}
	}
	to, e := dataaggregator.Lookup[*ctdf.Stop](query.Stop{Context: ctx, Identifier: q.Get("destination")})
	if e != nil || to == nil {
		return preview.Card{}
	}
	loc, e := time.LoadLocation(from.Timezone)
	if e != nil {
		return preview.Card{}
	}
	card := preview.Card{Kind: "Journey planner", Title: from.PrimaryName + " → " + to.PrimaryName, Subtitle: "Compare journey options", Stamp: stamp(now.In(loc))}
	destLoc, err := time.LoadLocation(to.Timezone)
	if err != nil || to.Timezone == "" {
		destLoc = loc
	}
	search := query.JourneyPlan{
		Context: ctx, OriginStop: from, DestinationStop: to, Count: 1, StartDateTime: now,
		MaxChanges: 3, MaxTransferDistanceMetres: 1000, MaxJourneyDuration: 12 * time.Hour,
		MaxExpandedLabels: 50000, MaxSearchDuration: 1500 * time.Millisecond,
	}
	var ready time.Time
	if q.Has("readyAfter") {
		ready, err = time.Parse(time.RFC3339, q.Get("readyAfter"))
		if err != nil {
			return card
		}
		search.Count = 3
	}
	roundTrip := q.Has("returnDatetime")
	if roundTrip {
		card.Kind = "Return journey"
		card.Title = from.PrimaryName + " ↔ " + to.PrimaryName
		card.Subtitle = "Compare outward and return options"
		search.Count = 3
		depart, arrive := q.Get("returnDatetime"), ""
		if q.Get("returnMode") == "arrive" {
			depart, arrive = "", depart
		}
		search.ReturnDateTime, search.ReturnArrivalBy, err = plannerReturnTimes(depart, arrive)
		if err != nil {
			return card
		}
	}
	if q.Has("datetime") {
		t, e := time.Parse(time.RFC3339, q.Get("datetime"))
		if e != nil {
			return card
		}
		if q.Get("timeMode") == "arrive" {
			search.ArrivalByDateTime = t
		} else {
			search.StartDateTime = t
		}
	}
	if search.ArrivalByDateTime.IsZero() && search.StartDateTime.Before(ready) {
		search.StartDateTime = ready
	}
	if n, e := strconv.Atoi(q.Get("maxChanges")); e == nil && n >= 0 && n <= 6 {
		search.MaxChanges = n
	}
	if n, e := strconv.Atoi(q.Get("maxWalking")); e == nil && n >= 0 && n <= 5000 {
		search.MaxTransferDistanceMetres = n
	}
	if q.Has("exclude") {
		search.ExcludedJourneyRefs = []string{q.Get("exclude")}
	}
	plans, e := dataaggregator.Lookup[*ctdf.JourneyPlanResults](search)
	if e != nil || plans == nil || len(plans.JourneyPlans) == 0 {
		return card
	}
	// Preserve result indices until the planner's compatible pairs have been checked.
	if roundTrip {
		for _, pair := range plans.RoundTrips {
			out, back := plans.JourneyPlans[pair.OutwardIndex], plans.ReturnJourneyPlans[pair.ReturnIndex]
			if out.StartTime.Before(ready) {
				continue
			}
			card.Subtitle = "Example return trip"
			card.Rows = []preview.Row{
				{Label: "Outward", Text: out.StartTime.In(loc).Format("Mon 2 Jan · 15:04") + " → " + out.ArrivalTime.In(destLoc).Format("2 Jan 15:04")},
				{Label: "Return", Text: back.StartTime.In(destLoc).Format("Mon 2 Jan · 15:04") + " → " + back.ArrivalTime.In(loc).Format("2 Jan 15:04")},
			}
			return card
		}
		return card
	}
	index := slices.IndexFunc(plans.JourneyPlans, func(plan ctdf.JourneyPlan) bool { return !plan.StartTime.Before(ready) })
	if index < 0 {
		return card
	}
	plan := &plans.JourneyPlans[index]
	hydratePlannerReferences(ctx, plans)
	legs := 0
	for _, leg := range plan.RouteItems {
		if leg.Journey == nil {
			continue
		}
		legs++
		if len(card.Rows) < 3 {
			card.Rows = append(card.Rows, preview.Row{Label: leg.StartTime.In(loc).Format("15:04"), Text: stopName(leg.OriginStop, "") + " → " + stopName(leg.DestinationStop, leg.Journey.DestinationDisplay)})
		}
	}
	changes := fmt.Sprintf("%d changes", max(0, legs-1))
	if legs == 2 {
		changes = "1 change"
	}
	if legs == 1 {
		changes = "no changes"
	}
	card.Summary = fmt.Sprintf("One option leaves at %s and arrives at %s with %s.", plan.StartTime.In(loc).Format("15:04 on Mon 2 Jan"), plan.ArrivalTime.In(destLoc).Format("15:04"), changes)
	card.Subtitle = fmt.Sprintf("Example trip · %s – %s · %d min · %s", plan.StartTime.In(loc).Format("2 Jan 15:04"), plan.ArrivalTime.In(destLoc).Format("15:04"), int(plan.ArrivalTime.Sub(plan.StartTime).Minutes()), changes)
	return card
}
