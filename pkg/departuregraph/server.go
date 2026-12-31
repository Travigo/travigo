package departuregraph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

type Server struct {
	graph   Provider
	planner interface {
		Plan(context.Context, PlanRequest) (PlanResponse, error)
	}
	stats             func() Stats
	liveReady         func(context.Context) error
	requests          *requestTracker
	planRequests      *requestTracker
	departureRequests *requestTracker
}

func NewServer(graph *Graph) *Server {
	server := &Server{
		graph: graph, planner: graph, stats: graph.Stats,
		requests: newRequestTracker(), planRequests: newRequestTracker(), departureRequests: newRequestTracker(),
	}
	if graph != nil {
		if checker, ok := graph.loader.(interface{ checkLiveDepartures(context.Context) error }); ok {
			server.liveReady = checker.checkLiveDepartures
		}
	}
	return server
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", s.handleLive)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /v1/stats", s.handleStats)
	mux.HandleFunc("POST "+departuresPath, s.handleDepartures)
	mux.HandleFunc("POST "+plansPath, s.handlePlans)
	return mux
}

func (s *Server) handleLive(w http.ResponseWriter, _ *http.Request) {
	writeGraphJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handlePlans(w http.ResponseWriter, r *http.Request) {
	started := s.requests.begin()
	planStarted := s.planRequests.begin()
	failed := true
	defer func() {
		s.requests.finish(started, failed)
		s.planRequests.finish(planStarted, failed)
	}()
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*1024))
	decoder.DisallowUnknownFields()
	var request PlanRequest
	if err := decoder.Decode(&request); err != nil {
		writeGraphError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if (len(request.OriginRefs) == 0) == (request.OriginLocation == nil) || (len(request.DestinationRefs) == 0) == (request.DestinationLocation == nil) {
		writeGraphError(w, http.StatusBadRequest, "request requires exactly one origin and one destination")
		return
	}
	if len(request.OriginRefs) > 256 || len(request.DestinationRefs) > 256 || len(request.ExcludedJourneyRefs) > 256 || len(request.ExcludedRuns) > 256 || len(request.ExcludedBoardings) > 256 || request.Count < 0 || request.Count > 20 {
		writeGraphError(w, http.StatusBadRequest, "request limits are invalid")
		return
	}
	result, err := s.planner.Plan(r.Context(), request)
	if errors.Is(err, ErrGraphNotReady) {
		writeGraphError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		writeGraphError(w, http.StatusInternalServerError, fmt.Sprintf("plan journey: %v", err))
		return
	}
	failed = false
	writeGraphJSON(w, http.StatusOK, result)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	stats := s.stats()
	if !stats.TopologyReady || !stats.StaticRoutingReady || !stats.ServingToday {
		writeGraphJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "building"})
		return
	}
	writeGraphJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Boards can read live departures while the graph builds. Keep the service
// reachable during that period when MongoDB can serve those requests.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	stats := s.stats()
	if stats.TopologyReady && stats.StaticRoutingReady && stats.ServingToday {
		writeGraphJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if s.liveReady != nil {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := s.liveReady(ctx); err == nil {
			writeGraphJSON(w, http.StatusOK, map[string]string{"status": "live departures"})
			return
		}
	}
	writeGraphJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "building"})
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	now := time.Now()
	writeGraphJSON(w, http.StatusOK, ServiceStats{
		Stats:             s.stats(),
		GeneratedAt:       now,
		Requests:          s.requests.stats(now),
		PlanRequests:      s.planRequests.stats(now),
		DepartureRequests: s.departureRequests.stats(now),
		Memory:            currentMemoryStats(),
	})
}

func (s *Server) handleDepartures(w http.ResponseWriter, r *http.Request) {
	started := s.requests.begin()
	departureStarted := s.departureRequests.begin()
	failed := true
	defer func() {
		s.requests.finish(started, failed)
		s.departureRequests.finish(departureStarted, failed)
	}()

	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*1024))
	decoder.DisallowUnknownFields()
	var request departuresRequest
	if err := decoder.Decode(&request); err != nil {
		writeGraphError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if len(request.StopRefs) == 0 || len(request.StopRefs) > 256 {
		writeGraphError(w, http.StatusBadRequest, "stopRefs must contain between 1 and 256 identifiers")
		return
	}
	serviceDate, err := time.Parse(ctdf.YearMonthDayFormat, request.ServiceDate)
	if err != nil {
		writeGraphError(w, http.StatusBadRequest, "serviceDate must use YYYY-MM-DD")
		return
	}
	// Performance Review [Set E] [PR084] [P2] (indexing): Zero means unlimited materialization, and
	// arbitrary service dates enter the persistent lazy-fill graph. Even an empty
	// off-window fill can rebuild the full construction maps under the write lock;
	// distinct dates retain buckets until a successful rolling compaction. Give HTTP
	// requests a finite default and an allowed date window, or use a separately
	// bounded ephemeral cache for dates outside the resident graph.
	if request.Limit < 0 || request.Limit > 20000 {
		writeGraphError(w, http.StatusBadRequest, "limit must be between 0 and 20000")
		return
	}
	var notBefore time.Time
	if request.NotBefore != "" {
		notBefore, err = time.Parse(time.RFC3339Nano, request.NotBefore)
		if err != nil {
			writeGraphError(w, http.StatusBadRequest, "notBefore must use RFC3339")
			return
		}
	}
	primary := request.PrimaryStopRef
	if primary == "" {
		primary = request.StopRefs[0]
	}
	otherRefs := make([]string, 0, len(request.StopRefs))
	for _, stopRef := range request.StopRefs {
		if stopRef != "" && stopRef != primary {
			otherRefs = append(otherRefs, stopRef)
		}
	}

	stop := &ctdf.Stop{
		PrimaryIdentifier: primary,
		OtherIdentifiers:  otherRefs,
	}
	journeys, err := s.graph.JourneysForStopWindow(r.Context(), stop, serviceDate, notBefore, request.Limit)
	if err != nil {
		writeGraphError(w, http.StatusServiceUnavailable, fmt.Sprintf("load departures: %v", err))
		return
	}
	failed = false
	writeGraphJSON(w, http.StatusOK, departuresResponse{Journeys: journeys})
}

func writeGraphError(w http.ResponseWriter, status int, message string) {
	writeGraphJSON(w, status, map[string]string{"error": message})
}

func writeGraphJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
