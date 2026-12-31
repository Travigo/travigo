package routes

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"

	"github.com/stretchr/testify/require"
)

func TestMCPTransport(t *testing.T) {
	query := NewMCPTransport()
	status, body := query(context.Background(), "stops.search", nil, nil)
	require.Equal(t, 400, status, string(body))
	require.Contains(t, string(body), "Missing")
	status, body = query(context.Background(), "planner.plan", map[string]string{"origin": "a", "destination": "b"}, url.Values{"count": {"invalid"}})
	require.Equal(t, 400, status, string(body))
	require.Contains(t, string(body), "count")
	path, ok := mcpPath("service_alerts.matching", map[string]string{"identifiers": "GB:1,GB:2/3?view=bad"})
	require.True(t, ok)
	require.Equal(t, "/service_alerts.matching/GB:1%2CGB:2%2F3%3Fview=bad", path)
}

func TestMCPCompactDepartures(t *testing.T) {
	previous := dataaggregator.GlobalAggregator
	t.Cleanup(func() { dataaggregator.GlobalAggregator = previous })
	var queries []query.DepartureBoard
	dataaggregator.GlobalAggregator = dataaggregator.Aggregator{}
	dataaggregator.GlobalAggregator.RegisterSource(boardTestSource{
		stop: &ctdf.Stop{Timezone: "Europe/London"}, queries: &queries,
		items: []*ctdf.DepartureBoard{{OccurrenceIdentifier: "visit", ServiceDate: ctdf.DateOf(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)), Time: time.Date(2026, 11, 4, 1, 30, 0, 0, time.UTC)}},
	})
	status, body := NewMCPTransport()(context.Background(), "stops.departures", map[string]string{"id": "GB:1"}, url.Values{"view": {"compact"}, "datetime": {"2026-11-04T01:00:00Z"}})
	require.Equal(t, 200, status, string(body))
	require.Contains(t, string(body), "visit")
	require.Len(t, queries, 1)
}
