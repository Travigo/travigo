package mcpserver

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestDailyUsage(t *testing.T) {
	day := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	store := miniredis.RunT(t)
	store.SetTime(day)
	client := redis.NewClient(&redis.Options{Addr: store.Addr()})
	defer client.Close()
	for _, id := range []string{"a", "a", "b"} {
		require.NoError(t, recordUsage(client, day, id, "stops.search", "success"))
	}
	require.NoError(t, recordUsage(client, day, "a", "planner.plan", "error"))
	u, err := readUsage(t.Context(), client, day)
	require.NoError(t, err)
	require.EqualValues(t, 2, u.Users)
	require.Equal(t, map[string]string{"stops.search:success": "3", "planner.plan:error": "1"}, u.Calls)
	store.FastForward(30 * 24 * time.Hour)
	require.Empty(t, store.Keys())
}
