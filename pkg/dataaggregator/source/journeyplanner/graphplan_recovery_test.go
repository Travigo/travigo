package journeyplanner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/database"
	"github.com/travigo/travigo/pkg/departuregraph"
	"github.com/travigo/travigo/pkg/realtime/nationalrail/railutils"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
	"github.com/travigo/travigo/pkg/redis_client"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

type recoveryPlanTransport func(*http.Request) (*http.Response, error)

func (f recoveryPlanTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPlanWidensAfterLiveValidationDiscardsCandidates(t *testing.T) {
	mock := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	for _, partial := range []bool{false, true} {
		mock.Run(fmt.Sprintf("one_survivor=%t", partial), func(mt *mtest.T) {
			mr := miniredis.RunT(mt.T)
			client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			oldDB, oldRedis := database.Instance, redis_client.Client
			database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
			redis_client.Client = client
			mt.Cleanup(func() { database.Instance = oldDB; redis_client.Client = oldRedis; client.Close() })
			start := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
			attempts := 0
			var deadline time.Time
			responseFor := recoveryPlanTransport(func(r *http.Request) (*http.Response, error) {
				var req departuregraph.PlanRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				attempts++
				gotDeadline, ok := r.Context().Deadline()
				if !ok {
					mt.Fatal("missing graph deadline")
				}
				if attempts == 1 {
					deadline = gotDeadline
				}
				if !gotDeadline.Equal(deadline) {
					mt.Fatal("recovery reset the graph deadline")
				}
				if attempts == 2 {
					if len(req.ExcludedRuns) == 0 || req.ExcludedRuns[0].ServiceDate != "2026-12-15" || req.ExcludedRuns[0].JourneyRef != "cancelled-1" {
						mt.Fatalf("missing cancelled run: %+v", req)
					}
					if req.MaxExpandedLabels != 60 {
						mt.Fatalf("remaining labels=%d", req.MaxExpandedLabels)
					}
				}
				excluded := map[string]bool{}
				for _, ref := range req.ExcludedJourneyRefs {
					excluded[ref] = true
				}
				candidates := []string{"cancelled-1", "cancelled-2", "cancelled-3", "cancelled-4", "kings-cross-backup"}
				if partial {
					candidates = []string{"cancelled-1", "cancelled-2", "valid-direct", "kings-cross-backup", "later-backup"}
				}
				var plans []departuregraph.Plan
				var docs, alerts []bson.D
				for j, ref := range candidates {
					if excluded[ref] {
						continue
					}
					dep := start.Add(time.Duration(j+1) * time.Minute)
					arr := dep.Add(time.Hour)
					plans = append(plans, departuregraph.Plan{StartTime: dep, ArrivalTime: arr, Legs: []departuregraph.PlanLeg{{Type: ctdf.JourneyPlanRouteItemTypeJourney, JourneyRef: ref, OriginStopRef: "origin", DestinationStopRef: "dest", StartTime: dep, ArrivalTime: arr}}})
					journey := ctdf.Journey{PrimaryIdentifier: ref, Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{OriginStopRef: "origin", DestinationStopRef: "dest", OriginDepartureTime: ctdf.ServiceTimeAt(dep.Clock()), DestinationArrivalTime: ctdf.ServiceTimeAt(arr.Clock())})}
					b, err := bson.Marshal(journey)
					if err != nil {
						return nil, err
					}
					var doc bson.D
					if err := bson.Unmarshal(b, &doc); err != nil {
						return nil, err
					}
					docs = append(docs, doc)
					if strings.HasPrefix(ref, "cancelled") {
						alerts = append(alerts, bson.D{{Key: "matchedidentifiers", Value: bson.A{ref}}})
					}
					if len(plans) >= req.Count {
						break
					}
				}
				mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+"."+database.JourneysCollectionName, mtest.FirstBatch, docs...), mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch, alerts...))
				body, _ := json.Marshal(departuregraph.PlanResponse{Plans: plans, ExpandedLabels: 40})
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
			})
			count := 1
			if partial {
				count = 3
			}
			s := Source{JourneyGraph: departuregraph.NewClient("http://journey-graph", &http.Client{Transport: responseFor})}
			result, err := s.JourneyPlanQuery(query.JourneyPlan{OriginStop: &ctdf.Stop{PrimaryIdentifier: "origin"}, DestinationStop: &ctdf.Stop{PrimaryIdentifier: "dest"}, StartDateTime: start, Count: count, MaxExpandedLabels: 100})
			if err != nil {
				mt.Fatal(err)
			}
			if attempts != 2 || len(result.JourneyPlans) != count || result.SearchTruncated || result.ExpandedLabels != 80 {
				mt.Fatalf("count=%d, attempts=%d, results=%d, reason=%q", count, attempts, len(result.JourneyPlans), result.SearchTruncatedReason)
			}
			want := "kings-cross-backup"
			if partial {
				want = "valid-direct"
			}
			if got := result.JourneyPlans[0].RouteItems[0].Journey.PrimaryIdentifier; got != want {
				mt.Fatalf("first viable journey = %q, want %q", got, want)
			}
		})
	}
}

func TestPlanRecoveryKeepsTrainBoardableFromAnEarlierFeeder(t *testing.T) {
	mock := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	run := func(mt *mtest.T, scenario string) {
		mr := miniredis.RunT(mt.T)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		oldDB, oldRedis := database.Instance, redis_client.Client
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		redis_client.Client = client
		mt.Cleanup(func() { database.Instance = oldDB; redis_client.Client = oldRedis; client.Close() })
		at := func(minutes int) time.Time { return time.Date(2026, 12, 15, 18, minutes, 0, 0, time.UTC) }
		leg := func(id, origin, dest string, dep, arr int) departuregraph.PlanLeg {
			return departuregraph.PlanLeg{Type: ctdf.JourneyPlanRouteItemTypeJourney, JourneyRef: id, OriginStopRef: origin, DestinationStopRef: dest, JourneyDestinationStopIndex: 1, StartTime: at(dep), ArrivalTime: at(arr)}
		}
		fastFeeder := leg("fast-feeder", "origin", "hub", 5, 25)
		safeFeeder := leg("earlier-feeder", "origin", "hub", 1, 23)
		train := leg("onward-train", "hub", "dest", 30, 70)
		minimum := departuregraph.DefaultSameStopChangeSeconds
		train.SameStopChangeSeconds = &minimum
		journeyFor := func(l departuregraph.PlanLeg) *ctdf.Journey {
			return &ctdf.Journey{PrimaryIdentifier: l.JourneyRef, Calls: ctdf.JourneyCallsFromLegs(&ctdf.JourneyPathItem{
				OriginStopRef: l.OriginStopRef, DestinationStopRef: l.DestinationStopRef,
				OriginDepartureTime: ctdf.ServiceTimeAt(l.StartTime.Clock()), DestinationArrivalTime: ctdf.ServiceTimeAt(l.ArrivalTime.Clock()),
			})}
		}
		rt := &ctdf.RealtimeJourney{PrimaryIdentifier: "late-feeder-live", JourneyRunDate: ctdf.DateOf(at(0)), ModificationDateTime: time.Now(), Journey: journeyFor(fastFeeder)}
		switch scenario {
		case "missed connection":
			// One minute is insufficient for this same-stop change.
			rt.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "hub", JourneyStopIndex: 1, ArrivalTime: at(29)})
		case "already departed":
			rt.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "origin", JourneyStopIndex: 0, DepartureTime: at(-1)})
		case "cancelled feeder":
			rt.Cancelled = true
		}
		if err := realtimestore.SaveRealtimeJourney(context.Background(), rt); err != nil {
			mt.Fatal(err)
		}

		attempts := 0
		transport := recoveryPlanTransport(func(r *http.Request) (*http.Response, error) {
			var req departuregraph.PlanRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			attempts++
			if len(req.ExcludedJourneyRefs) != 0 {
				mt.Fatalf("missed connection excluded a journey: %v", req.ExcludedJourneyRefs)
			}
			plans := []departuregraph.Plan{{StartTime: fastFeeder.StartTime, ArrivalTime: train.ArrivalTime, Legs: []departuregraph.PlanLeg{fastFeeder, train}}}
			legs := []departuregraph.PlanLeg{fastFeeder, train}
			if attempts == 2 {
				if scenario == "cancelled feeder" {
					if len(req.ExcludedRuns) != 1 || req.ExcludedRuns[0].JourneyRef != fastFeeder.JourneyRef || req.ExcludedRuns[0].ServiceDate != "2026-12-15" {
						mt.Fatalf("bad exclusions %+v", req.ExcludedRuns)
					}
					plans = nil
				} else if len(req.ExcludedRuns) > 0 {
					mt.Fatalf("unexpected exclusions %+v", req.ExcludedRuns)
				}
				legs = nil
			}
			if req.Count > 1 {
				plans = append(plans, departuregraph.Plan{StartTime: safeFeeder.StartTime, ArrivalTime: train.ArrivalTime, Legs: []departuregraph.PlanLeg{safeFeeder, train}})
				legs = append(legs, safeFeeder)
			}
			var docs []bson.D
			for _, l := range legs {
				raw, err := bson.Marshal(journeyFor(l))
				if err != nil {
					return nil, err
				}
				var doc bson.D
				if err := bson.Unmarshal(raw, &doc); err != nil {
					return nil, err
				}
				docs = append(docs, doc)
			}
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+"."+database.JourneysCollectionName, mtest.FirstBatch, docs...), mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch))
			body, err := json.Marshal(departuregraph.PlanResponse{Plans: plans})
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
		})
		s := Source{JourneyGraph: departuregraph.NewClient("http://journey-graph", &http.Client{Transport: transport})}
		result, err := s.JourneyPlanQuery(query.JourneyPlan{OriginStop: &ctdf.Stop{PrimaryIdentifier: "origin"}, DestinationStop: &ctdf.Stop{PrimaryIdentifier: "dest"}, StartDateTime: at(0), Count: 1})
		if err != nil {
			mt.Fatal(err)
		}
		if attempts != 2 || len(result.JourneyPlans) != 1 {
			mt.Fatalf("attempts=%d, plans=%+v", attempts, result.JourneyPlans)
		}
		var queries []bson.Raw
		for _, event := range mt.GetAllStartedEvents() {
			if event.CommandName == "find" && event.Command.Lookup("find").StringValue() == database.JourneysCollectionName {
				queries = append(queries, event.Command)
			}
		}
		if len(queries) != 2 {
			mt.Fatalf("schedule queries: %v", queries)
		}
		ids, err := queries[1].Lookup("filter", "primaryidentifier", "$in").Array().Values()
		if err != nil || len(ids) != 1 || ids[0].StringValue() != safeFeeder.JourneyRef {
			mt.Fatalf("reloaded schedules: %v", queries[1])
		}
		items := result.JourneyPlans[0].RouteItems
		if len(items) != 2 || items[0].Journey.PrimaryIdentifier != safeFeeder.JourneyRef || items[1].Journey.PrimaryIdentifier != train.JourneyRef {
			mt.Fatalf("got %+v, want earlier feeder and the same onward train", items)
		}
	}

	for _, scenario := range []string{"missed connection", "already departed", "cancelled feeder"} {
		mock.Run(scenario, func(mt *mtest.T) { run(mt, scenario) })
	}
}

func TestRecoveryReloadsAmendmentAndBoardsLaterLiveVisit(t *testing.T) {
	mock := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mock.Run("cancelled first visit and retimed second visit", func(mt *mtest.T) {
		mr := miniredis.RunT(mt.T)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		oldDB, oldRedis := database.Instance, redis_client.Client
		database.Instance = &database.MongoInstance{Client: mt.Client, Database: mt.DB}
		redis_client.Client = client
		mt.Cleanup(func() { database.Instance = oldDB; redis_client.Client = oldRedis; client.Close() })
		at := func(minute int) time.Time { return time.Date(2026, 12, 15, 10, minute, 0, 0, time.UTC) }
		path := func(from, to string, dep, arr int) *ctdf.JourneyPathItem {
			return &ctdf.JourneyPathItem{OriginStopRef: from, DestinationStopRef: to, OriginDepartureTime: ctdf.ServiceTimeAt(10, dep, 0), DestinationArrivalTime: ctdf.ServiceTimeAt(10, arr, 0)}
		}
		base := ctdf.Journey{PrimaryIdentifier: "train", Calls: ctdf.JourneyCallsFromLegs(path("a", "c", 0, 40))}
		amendment := ctdf.Journey{PrimaryIdentifier: "change", Expiry: time.Now().Add(time.Hour), DataSource: &ctdf.DataSourceReference{DatasetID: railutils.DarwinAmendmentDataset},
			Calls: ctdf.JourneyCallsFromLegs(path("a", "b", 0, 10), path("b", "a", 10, 19), path("a", "c", 20, 40))}
		liveJourney := base
		liveJourney.ApplyRouteAmendment(&amendment)
		live := &ctdf.RealtimeJourney{PrimaryIdentifier: "live", JourneyRunDate: ctdf.DateOf(at(0)), ModificationDateTime: time.Now(), Journey: &liveJourney}
		live.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "a", JourneyStopIndex: 0, Cancelled: true})
		live.SetRealtimeStop(&ctdf.RealtimeJourneyStops{StopRef: "a", JourneyStopIndex: 2})
		if err := realtimestore.SaveRealtimeJourney(mt.Context(), live); err != nil {
			mt.Fatal(err)
		}
		doc := func(j ctdf.Journey) bson.D {
			raw, err := bson.Marshal(j)
			if err != nil {
				mt.Fatal(err)
			}
			var d bson.D
			if err := bson.Unmarshal(raw, &d); err != nil {
				mt.Fatal(err)
			}
			return d
		}
		attempts := 0
		transport := recoveryPlanTransport(func(r *http.Request) (*http.Response, error) {
			attempts++
			var req departuregraph.PlanRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			leg := departuregraph.PlanLeg{Type: ctdf.JourneyPlanRouteItemTypeJourney, JourneyRef: "train", AmendmentRef: "change", ServiceDate: "2026-12-15", OriginStopRef: "a", DestinationStopRef: "c", StartTime: at(0), ArrivalTime: at(40), JourneyDestinationStopIndex: 3}
			docs := []bson.D{doc(base), doc(amendment)}
			if attempts > 1 {
				if len(req.ExcludedRuns) != 0 || len(req.ExcludedBoardings) != 1 || req.ExcludedBoardings[0] != (departuregraph.AmendedBoarding{AmendmentRef: "change", Index: 0}) {
					mt.Fatalf("wrong exclusions: %+v", req)
				}
				leg.JourneyOriginStopIndex = 2
				leg.StartTime = at(21)
				amendment.Calls[2].Departure = ctdf.ServiceTimeAt(10, 21, 0)
				docs = []bson.D{doc(amendment)}
			}
			mt.AddMockResponses(mtest.CreateCursorResponse(0, mt.DB.Name()+"."+database.JourneysCollectionName, mtest.FirstBatch, docs...), mtest.CreateCursorResponse(0, mt.DB.Name()+".service_alerts", mtest.FirstBatch))
			body, _ := json.Marshal(departuregraph.PlanResponse{Plans: []departuregraph.Plan{{StartTime: leg.StartTime, ArrivalTime: leg.ArrivalTime, Legs: []departuregraph.PlanLeg{leg}}}})
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
		})
		source := Source{JourneyGraph: departuregraph.NewClient("http://journey-graph", &http.Client{Transport: transport})}
		result, err := source.JourneyPlanQuery(query.JourneyPlan{OriginStop: &ctdf.Stop{PrimaryIdentifier: "a"}, DestinationStop: &ctdf.Stop{PrimaryIdentifier: "c"}, StartDateTime: at(-5), Count: 1, MaxExpandedLabels: 100})
		if err != nil || attempts != 2 || len(result.JourneyPlans) != 1 {
			mt.Fatalf("attempts=%d result=%+v err=%v", attempts, result, err)
		}
		item := result.JourneyPlans[0].RouteItems[0]
		if !item.AmendedPath || item.JourneyOriginStopIndex != 2 || !item.StartTime.Equal(at(21)) || item.Journey.PrimaryIdentifier != "train" {
			mt.Fatalf("wrong boarding: %+v", item)
		}
	})
}
