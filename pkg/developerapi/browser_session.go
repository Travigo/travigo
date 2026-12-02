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

var capacityOnce sync.Once
var lookupCapacity chan struct{}
var boardCapacity chan struct{}
var realtimeCapacity chan struct{}
var plannerCapacity chan struct{}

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
		sessionPrincipal := safePrincipal(sessionID)
		buckets = append(buckets, quotaBucket{
			Key:  "travigo:browser:" + ipSlot + ":session:" + sessionPrincipal,
			Rate: 120, Burst: 12, Cost: operation.Cost,
		})
	}
	return admitBuckets(operation, buckets)
}

func browserTransportRequest(c *fiber.Ctx, operation *operationPolicy) error {
	c.Set(fiber.HeaderCacheControl, "private, no-store")
	if !strings.EqualFold(c.Method(), fiber.MethodGet) {
		return problem(c, fiber.StatusMethodNotAllowed, "method_not_allowed", "Browser transport access only allows reads")
	}
	if operation == nil {
		return problem(c, fiber.StatusUnauthorized, "browser_operation_not_allowed", "This transport operation is not available to the WebUI")
	}
	preparePublicTransportRequest(c, operation)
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
		limit = min64(limit, int64(12)/operation.Cost)
	}
	if decision.Fallback {
		limit = 10
	}
	c.Set("Travigo-RateLimit-Limit", strconv.FormatInt(limit, 10))
	c.Set("Travigo-RateLimit-Remaining", strconv.FormatInt(decision.AvailableRequests, 10))
	if !decision.Admitted {
		return browserRateLimited(c, decision)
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
			AvailableRequests: min64(30-ipWindow.count, 10-session.count)}, nil
	}
	ipWindow.count++
	session.count++
	browserFallbackState.windows[ipKey] = ipWindow
	browserFallbackState.windows[sessionKey] = session
	return admissionResult{Fallback: true, Admitted: true, AvailableRequests: min64(30-ipWindow.count, 10-session.count)}, nil
}

func min64(left, right int64) int64 {
	if left < right {
		return left
	}
	return right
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

func safePrincipal(value string) string {
	return hashPrincipal(value)
}

func hashPrincipal(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:16])
}

func browserRateLimited(c *fiber.Ctx, decision admissionResult) error {
	if decision.RetryAfterSeconds < 1 {
		decision.RetryAfterSeconds = 1
	}
	c.Set(fiber.HeaderRetryAfter, strconv.FormatInt(decision.RetryAfterSeconds, 10))
	return problem(c, fiber.StatusTooManyRequests, "browser_rate_limit_exceeded", "The browser request limit has been reached")
}

func IsSharedTransportPath(path string) bool {
	path = strings.ToLower(path)
	for _, prefix := range []string{"/core/stops", "/core/stop_groups", "/core/operators", "/core/operator_groups", "/core/services", "/core/journeys", "/core/realtime_journeys", "/core/planner", "/core/service_alerts"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func acquireTransportCapacity(group string) (func(), bool) {
	capacityOnce.Do(func() {
		lookupCapacity = make(chan struct{}, envLimit("TRAVIGO_DEVELOPER_MAX_INFLIGHT_LOOKUPS", 128, 1, 1024))
		boardCapacity = make(chan struct{}, envLimit("TRAVIGO_DEVELOPER_MAX_INFLIGHT_BOARDS", 16, 1, 256))
		realtimeCapacity = make(chan struct{}, envLimit("TRAVIGO_DEVELOPER_MAX_INFLIGHT_REALTIME", 24, 1, 512))
		plannerCapacity = make(chan struct{}, envLimit("TRAVIGO_DEVELOPER_MAX_INFLIGHT_PLANNER", 3, 1, 64))
	})
	var capacity chan struct{}
	switch group {
	case "lookups":
		capacity = lookupCapacity
	case "boards":
		capacity = boardCapacity
	case "realtime":
		capacity = realtimeCapacity
	case "planner":
		capacity = plannerCapacity
	default:
		return nil, false
	}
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
