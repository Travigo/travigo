package developerapi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

var trustedProxyOnce sync.Once
var trustedProxyRanges []*net.IPNet
var trustedProxyError error

var capacities = sync.OnceValue(func() map[string]chan struct{} {
	return map[string]chan struct{}{
		"lookups":  make(chan struct{}, envLimit("TRAVIGO_DEVELOPER_MAX_INFLIGHT_LOOKUPS", 128, 1, 1024)),
		"boards":   make(chan struct{}, envLimit("TRAVIGO_DEVELOPER_MAX_INFLIGHT_BOARDS", 16, 1, 256)),
		"realtime": make(chan struct{}, envLimit("TRAVIGO_DEVELOPER_MAX_INFLIGHT_REALTIME", 24, 1, 512)),
		"planner":  make(chan struct{}, envLimit("TRAVIGO_DEVELOPER_MAX_INFLIGHT_PLANNER", 3, 1, 64)),
	}
})

var browserFallbackState = struct {
	sync.Mutex
	windows map[string]browserFallbackWindow
	calls   uint64
}{windows: make(map[string]browserFallbackWindow)}

type browserFallbackWindow struct {
	minute int64
	count  int64
}

// RegisterBrowserSessions keeps the former bootstrap routes alive while an
// older WebUI release is in circulation. Browser admission now uses a session
// ID and IP rate limit; these routes no longer issue credentials or cookies.
func RegisterBrowserSessions(router fiber.Router) {
	router.Post("/browser/session", func(c *fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "no-store")
		return c.JSON(fiber.Map{"expires_at": time.Now().UTC().Add(30 * time.Minute)})
	})
	router.Delete("/browser/session", func(c *fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "no-store")
		return c.SendStatus(fiber.StatusNoContent)
	})
}

func trustedClientIP(c *fiber.Ctx) (net.IP, error) {
	trustedProxyOnce.Do(loadTrustedProxyRanges)
	if trustedProxyError != nil {
		return nil, trustedProxyError
	}
	remote := c.Context().RemoteIP()
	if remote == nil {
		return nil, fmt.Errorf("remote address is unavailable")
	}
	current := remote
	if !isTrustedProxy(remote) {
		return current, nil
	}
	forwarded := strings.Split(c.Get("X-Forwarded-For"), ",")
	for i := len(forwarded) - 1; i >= 0 && isTrustedProxy(current); i-- {
		candidate := net.ParseIP(strings.TrimSpace(forwarded[i]))
		if candidate == nil {
			return nil, fmt.Errorf("trusted proxy supplied an invalid forwarded address")
		}
		current = candidate
	}
	return current, nil
}

func loadTrustedProxyRanges() {
	for _, value := range strings.Split(os.Getenv("TRAVIGO_TRUSTED_PROXY_CIDRS"), ",") {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		_, parsed, err := net.ParseCIDR(value)
		if err != nil {
			trustedProxyError = fmt.Errorf("invalid trusted proxy CIDR %q", value)
			return
		}
		trustedProxyRanges = append(trustedProxyRanges, parsed)
	}
}

func isTrustedProxy(ip net.IP) bool {
	for _, cidr := range trustedProxyRanges {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func admitBrowserTransport(ip net.IP, sessionID string, operation *operationPolicy) (admissionResult, error) {
	ipPrincipal := browserIPPrincipal(ip)
	ipSlot := "{" + ipPrincipal + "}"
	buckets := []quotaBucket{
		{Key: "travigo:browser:" + ipSlot + ":ip", Rate: 360, Burst: 36, Cost: operation.Cost},
	}
	if sessionID != "" {
		sessionPrincipal := hashPrincipal(sessionID)
		buckets = append(buckets, quotaBucket{
			Key:  "travigo:browser:" + ipSlot + ":session:" + sessionPrincipal,
			Rate: 120, Burst: 12, Cost: operation.Cost,
		})
	}
	return admitBuckets(buckets)
}

func browserTransportRequest(c *fiber.Ctx, operation *operationPolicy) error {
	c.Set(fiber.HeaderCacheControl, "private, no-store")
	ip, err := trustedClientIP(c)
	if err != nil {
		return problem(c, fiber.StatusServiceUnavailable, "client_ip_unavailable", "The client network identity is unavailable")
	}
	sessionID := strings.TrimSpace(c.Get("X-Travigo-Session-ID"))
	decision, err := admitBrowserTransport(ip, sessionID, operation)
	if err != nil {
		decision, err = fallbackBrowserTransport(ip, sessionID, operation)
		if err != nil {
			return problem(c, fiber.StatusServiceUnavailable, "browser_admission_unavailable", "Browser request admission is temporarily unavailable")
		}
	}
	limit := int64(36) / operation.Cost
	if sessionID != "" {
		limit = min(limit, int64(12)/operation.Cost)
	}
	if decision.Fallback {
		limit = 10
	}
	setRateHeaders(c, limit, decision)
	if !decision.Admitted {
		return problem(c, 429, "browser_rate_limit_exceeded", "The browser request limit has been reached")
	}
	releaseCapacity, acquired := acquireTransportCapacity(operation.Group)
	if !acquired {
		return problem(c, fiber.StatusServiceUnavailable, "capacity_unavailable", "The transport service is at its request capacity")
	}
	defer releaseCapacity()
	return c.Next()
}

// fallbackBrowserTransport is a deliberately small per-process budget for
// cheap lookups while Redis is unavailable. The IP limit remains effective
// even if a caller changes its client-generated session ID.
func fallbackBrowserTransport(ip net.IP, sessionID string, operation *operationPolicy) (admissionResult, error) {
	if sessionID == "" || operation.Group != "lookups" || operation.Cost != 1 {
		return admissionResult{}, fmt.Errorf("browser fallback requires a session ID and a cheap lookup")
	}
	now := time.Now().UTC()
	minute := now.Unix() / 60
	secondsRemaining := 60 - now.Unix()%60
	ipKey := "ip:" + browserIPPrincipal(ip)
	sessionKey := "session:" + browserIPPrincipal(ip) + ":" + hashPrincipal(sessionID)
	const maxBuckets = 8192

	browserFallbackState.Lock()
	defer browserFallbackState.Unlock()
	browserFallbackState.calls++
	if browserFallbackState.calls%128 == 0 || len(browserFallbackState.windows)+2 > maxBuckets {
		for key, window := range browserFallbackState.windows {
			if window.minute < minute {
				delete(browserFallbackState.windows, key)
			}
		}
	}
	if browserFallbackState.windows[ipKey].minute != minute && browserFallbackState.windows[sessionKey].minute != minute && len(browserFallbackState.windows)+2 > maxBuckets {
		return admissionResult{}, fmt.Errorf("browser fallback capacity is full")
	}
	ipWindow := browserFallbackState.windows[ipKey]
	session := browserFallbackState.windows[sessionKey]
	if ipWindow.minute != minute {
		ipWindow = browserFallbackWindow{minute: minute}
	}
	if session.minute != minute {
		session = browserFallbackWindow{minute: minute}
	}
	if ipWindow.count >= 30 || session.count >= 10 {
		return admissionResult{Fallback: true, Admitted: false, RetryAfterSeconds: secondsRemaining,
			AvailableRequests: min(30-ipWindow.count, 10-session.count)}, nil
	}
	ipWindow.count++
	session.count++
	browserFallbackState.windows[ipKey] = ipWindow
	browserFallbackState.windows[sessionKey] = session
	return admissionResult{Fallback: true, Admitted: true, AvailableRequests: min(30-ipWindow.count, 10-session.count)}, nil
}

func preparePublicTransportRequest(c *fiber.Ctx, operation *operationPolicy) {
	args := c.Context().QueryArgs()
	args.Del("isllm")
	args.Del("force_refresh")
	if operation.ID != "planner.plan" {
		return
	}
	args.Set("origin_location_stop_count", "8")
	args.Set("max_expanded_labels", "50000")
	args.Set("max_search_seconds", "5")
}

func browserIPPrincipal(ip net.IP) string {
	digest := sha256.Sum256(ip)
	return hex.EncodeToString(digest[:16])
}

func hashPrincipal(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:16])
}

func acquireTransportCapacity(group string) (func(), bool) {
	capacity := capacities()[group]
	select {
	case capacity <- struct{}{}:
		return func() { <-capacity }, true
	default:
		return nil, false
	}
}

func envLimit(name string, fallback, minimum, maximum int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < minimum || limit > maximum {
		return fallback
	}
	return limit
}
