package journeyperformance

import (
	"strings"
	"sync"
	"time"
)

const (
	performanceZoneCapacity = 128
	performanceZoneTTL      = 24 * time.Hour
)

type performanceZoneEntry struct {
	location *time.Location
	expires  time.Time
}

// Both observation creation and storage read the same immutable zone rules.
// Fixed-capacity FIFO means hits need no write lock and cannot grow the map.
type performanceZoneCache struct {
	mu      sync.RWMutex
	entries map[string]performanceZoneEntry
	order   [performanceZoneCapacity]string
	next    int
}

var performanceZones performanceZoneCache

func performanceLocation(name string, fallback *time.Location) *time.Location {
	switch name {
	case "":
		return fallback
	case "UTC":
		return time.UTC
	case "Local":
		return time.Local
	}
	return performanceZones.get(name, fallback, time.Now(), time.LoadLocation)
}

func (c *performanceZoneCache) get(name string, fallback *time.Location, now time.Time, load func(string) (*time.Location, error)) *time.Location {
	c.mu.RLock()
	entry, ok := c.entries[name]
	c.mu.RUnlock()
	if ok && entry.expires.After(now) {
		return entry.location
	}

	// Loading zone rules may involve filesystem I/O. Do not hold locks while
	// loading, nor retain the caller's potentially larger string buffer.
	key := strings.Clone(name)
	location, err := load(key)
	if err != nil {
		return fallback // failed lookups do not consume cache slots
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok = c.entries[key]
	if ok && entry.expires.After(now) {
		return entry.location // another caller loaded the same zone
	}
	if c.entries == nil {
		c.entries = make(map[string]performanceZoneEntry, performanceZoneCapacity)
	}
	if !ok {
		if old := c.order[c.next]; old != "" {
			delete(c.entries, old)
		}
		c.order[c.next] = key
		c.next = (c.next + 1) % performanceZoneCapacity
	}
	c.entries[key] = performanceZoneEntry{location: location, expires: now.Add(performanceZoneTTL)}
	return location
}

func observationExpiry(date, timezone string) time.Time {
	serviceDate, _ := time.Parse("2006-01-02", date)
	location := performanceLocation(timezone, time.UTC)
	serviceMidnight := time.Date(serviceDate.Year(), serviceDate.Month(), serviceDate.Day(), 0, 0, 0, 0, location)
	return serviceMidnight.AddDate(0, 0, performanceRetentionDays).UTC()
}
