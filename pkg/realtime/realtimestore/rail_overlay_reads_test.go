package realtimestore

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/redis_client"
)

type railOverlayHook struct {
	gets, batches, batchedGets int
}

func (*railOverlayHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *railOverlayHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "get" {
			h.gets++
		}
		return next(ctx, cmd)
	}
}
func (h *railOverlayHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		gets := 0
		for _, cmd := range cmds {
			if cmd.Name() == "get" {
				gets++
			}
		}
		if gets > 0 {
			h.batches++
			h.batchedGets += gets
		}
		return next(ctx, cmds)
	}
}

func TestRailDetailedSkipsConfirmedNonRailAndPipelinesReads(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	old := redis_client.Client
	redis_client.Client = client
	defer func() { redis_client.Client = old }()
	hook := &railOverlayHook{}
	client.AddHook(hook)
	// Establish the connection so its setup pipeline doesn't count.
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	*hook = railOverlayHook{}
	const id = "scheduled-run"
	buf, err := json.Marshal(ctdf.JourneyDetailedRail{CateringAvailable: true})
	if err != nil {
		t.Fatal(err)
	}
	server.Set(realtimeJourneyRailDetailedKey("loading", id), string(buf))

	bus := &ctdf.Service{TransportType: ctdf.TransportTypeBus}
	metro := &ctdf.Service{TransportType: ctdf.TransportTypeMetro}
	for _, tc := range []struct {
		name, id     string
		outer, inner *ctdf.Service
		wantReads    bool
	}{
		{"bus with stored timetable mode", id, nil, bus, false},
		{"bus with realtime service mode", id, bus, nil, false},
		{"unknown", id, nil, nil, true},
		{"conflicting rail-like mode", id, bus, metro, true},
		{"national rail replacement bus", "gb-nationalrailrealtime-example", nil, bus, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*hook = railOverlayHook{}
			journey := &ctdf.RealtimeJourney{PrimaryIdentifier: tc.id, Service: tc.outer, Journey: &ctdf.Journey{Service: tc.inner}}
			ApplyRailDetailed(t.Context(), journey)
			if hook.gets != 0 {
				t.Fatalf("unbatched reads: %+v", hook)
			}
			if tc.wantReads && (hook.batches != 1 || hook.batchedGets != 2) {
				t.Fatalf("want one two-command pipeline, got %+v", hook)
			}
			if !tc.wantReads && hook.batches != 0 {
				t.Fatalf("non-rail route read rail overlays: %+v", hook)
			}
			if tc.wantReads && tc.id == id && !journey.DetailedRailInformation.CateringAvailable {
				t.Fatal("valid loading data lost without allocation")
			}
		})
	}

	server.HSet(realtimeJourneyRailDetailedKey("allocation", id), "unexpected", "value")
	a, allocationErr, l, loadingErr := getRailDetailedParts(t.Context(), id)
	if allocationErr == nil || !strings.Contains(allocationErr.Error(), "WRONGTYPE") || loadingErr != nil || !l.CateringAvailable {
		t.Fatalf("mixed replies lost per-key decode: %+v %v, %+v %v", a, allocationErr, l, loadingErr)
	}
	result, err := GetRailDetailed(t.Context(), id)
	if err != nil || !result.CateringAvailable {
		t.Fatalf("could not recover valid loading: %+v %v", result, err)
	}
}
