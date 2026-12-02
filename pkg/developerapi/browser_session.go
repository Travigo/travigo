package developerapi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	group, ok := browserGroupLimits[operation.Group]
	if !ok {
		return admissionResult{}, fmt.Errorf("unsupported browser quota group %q", operation.Group)
	}
	ipPrincipal := browserIPPrincipal(ip)
	ipSlot := "{" + ipPrincipal + "}"
	ipGroup := groupPolicy{Rate: group.Rate * 3, Burst: group.Burst * 3}
	buckets := []quotaBucket{
		{Key: "travigo:browser:" + ipSlot + ":ip:total", Rate: 360, Burst: 36, Cost: operation.Cost},
		{Key: "travigo:browser:" + ipSlot + ":ip:" + operation.Group, Rate: ipGroup.Rate, Burst: ipGroup.Burst, Cost: 1},
	}
	if sessionID != "" {
		sessionPrincipal := safePrincipal(sessionID)
		sessionPrefix := "travigo:browser:" + ipSlot + ":session:" + sessionPrincipal
		buckets = append(buckets,
			quotaBucket{Key: sessionPrefix + ":total", Rate: 120, Burst: 12, Cost: operation.Cost},
			quotaBucket{Key: sessionPrefix + ":" + operation.Group, Rate: group.Rate, Burst: group.Burst, Cost: 1},
		)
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
	if err := validateBrowserOperation(c, operation); err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_request", err.Error())
	}
	releaseCapacity, acquired := acquireTransportCapacity(operation.Group)
	if !acquired {
		return problem(c, fiber.StatusServiceUnavailable, "capacity_unavailable", "The transport service is at its request capacity")
	}
	defer releaseCapacity()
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
	group := browserGroupLimits[operation.Group]
	limit := group.Burst
	if total := int64(36) / operation.Cost; total < limit {
		limit = total
	}
	if sessionID != "" {
		if total := int64(12) / operation.Cost; total < limit {
			limit = total
		}
	}
	if decision.Fallback {
		limit = 10
	}
	if operation.Group == "lookups" && sessionID != "" && !decision.Fallback {
		if limit > 10 {
			limit = 10
		}
	}
	c.Set("Travigo-RateLimit-Limit", strconv.FormatInt(limit, 10))
	c.Set("Travigo-RateLimit-Remaining", strconv.FormatInt(decision.AvailableRequests, 10))
	if !decision.Admitted {
		return browserRateLimited(c, decision)
	}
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
	ip := browserFallbackState.windows[ipKey]
	session := browserFallbackState.windows[sessionKey]
	if ip.minute != minute {
		ip = browserFallbackWindow{minute: minute}
	}
	if session.minute != minute {
		session = browserFallbackWindow{minute: minute}
	}
	if ip.count >= 30 || session.count >= 10 {
		return admissionResult{Fallback: true, Admitted: false, RetryAfterSeconds: secondsRemaining,
			AvailableRequests: min64(30-ip.count, 10-session.count)}, nil
	}
	ip.count++
	session.count++
	browserFallbackState.windows[ipKey] = ip
	browserFallbackState.windows[sessionKey] = session
	return admissionResult{Fallback: true, Admitted: true, AvailableRequests: min64(30-ip.count, 10-session.count)}, nil
}

func min64(left, right int64) int64 {
	if left < right {
		return left
	}
	return right
}

func validateBrowserOperation(c *fiber.Ctx, operation *operationPolicy) error {
	args := c.Context().QueryArgs()
	if err := rejectUnsupportedBrowserQuery(c, operation.ID); err != nil {
		return err
	}
	if args.Has("count") {
		maximum := 100
		if operation.ID == "planner.plan" {
			maximum = 8
		}
		if _, err := boundedIntQuery(c, "count", 1, maximum); err != nil {
			return err
		}
	}
	if args.Has("isllm") {
		return fmt.Errorf("isllm is not available on browser transport")
	}
	for _, name := range []string{"max_expanded_labels", "max_search_seconds", "origin_location_stop_count", "force_refresh"} {
		if args.Has(name) {
			return fmt.Errorf("%s is not available on browser transport", name)
		}
	}

	switch operation.ID {
	case "stops.list":
		if err := validateView(c, "map"); err != nil {
			return err
		}
		if err := validateBrowserTransportTypes(c, "transport_type"); err != nil {
			return err
		}
		return validateBrowserSpatialQuery(c, true)
	case "realtime_journeys.list":
		return validateBrowserSpatialQuery(c, false)
	case "stops.search":
		if name := c.Query("name"); utf8.RuneCountInString(name) > 100 {
			return fmt.Errorf("name must be at most 100 characters")
		}
		if err := validateBrowserTransportTypes(c, "transporttype", "transport_type"); err != nil {
			return err
		}
		if err := validateView(c, "web"); err != nil {
			return err
		}
	case "stops.get":
		return validateView(c, "summary", "detail")
	case "stops.detailed":
		return validateView(c, "web")
	case "stops.osm":
		if err := validateView(c, "map"); err != nil {
			return err
		}
		if args.Has("radius_metres") {
			if _, err := boundedIntQuery(c, "radius_metres", 0, 5000); err != nil {
				return err
			}
		}
	case "stop_groups.get", "operators.list", "operators.services", "operator_groups.get", "services.get", "operators.get":
		return validateView(c, "web")
	case "stops.departures", "stops.arrivals":
		if err := validateView(c, "compact"); err != nil {
			return err
		}
		if args.Has("pagination") || args.Has("cursor") {
			return fmt.Errorf("board pagination is not supported")
		}
		if err := validateBrowserDateTime(c); err != nil {
			return err
		}
	case "journeys.get":
		if err := validateView(c, "web"); err != nil {
			return err
		}
		if args.Has("realtime_only") {
			if _, err := strconv.ParseBool(c.Query("realtime_only")); err != nil {
				return fmt.Errorf("realtime_only must be a boolean")
			}
		}
		if args.Has("date") {
			if _, err := time.Parse("2006-01-02", c.Query("date")); err != nil {
				return fmt.Errorf("date must be an ISO 8601 calendar date (YYYY-MM-DD)")
			}
		}
	case "journeys.door_side":
		if err := validateView(c, "compact"); err != nil {
			return err
		}
		if args.Has("visit") {
			if _, err := boundedIntQuery(c, "visit", 1, 100); err != nil {
				return err
			}
		}
	case "realtime_journeys.get":
		if err := validateView(c, "web"); err != nil {
			return err
		}
		if value := c.Query("path_format"); value != "" && value != "calls" {
			return fmt.Errorf("path_format must be calls")
		}
	case "service_alerts.stop", "service_alerts.matching":
		if err := validateView(c, "web"); err != nil {
			return err
		}
		if operation.ID == "service_alerts.matching" {
			segments := splitPath(c.Path())
			identifiers, err := url.PathUnescape(segments[len(segments)-1])
			if err != nil {
				return fmt.Errorf("matching identifiers are invalid")
			}
			ids := strings.Split(identifiers, ",")
			if len(ids) > 50 {
				return fmt.Errorf("at most 50 identifiers may be matched")
			}
			for _, id := range ids {
				if strings.TrimSpace(id) == "" || len(id) > 128 {
					return fmt.Errorf("matching identifiers must contain 1 to 128 characters")
				}
			}
		}
	case "planner.plan":
		return validateBrowserPlannerQuery(c)
	}
	return nil
}

var browserQueryParameters = map[string][]string{
	"stops.list":              {"bounds", "point", "view", "transport_type"},
	"stops.search":            {"name", "transporttype", "transport_type", "view"},
	"stops.get":               {"view"},
	"stops.detailed":          {"view"},
	"stops.osm":               {"view", "radius_metres"},
	"stops.departures":        {"view", "count", "datetime"},
	"stops.arrivals":          {"view", "count", "datetime"},
	"stop_groups.get":         {"view"},
	"operators.list":          {"view"},
	"operators.get":           {"view"},
	"operators.services":      {"view"},
	"operator_groups.get":     {"view"},
	"services.get":            {"view"},
	"journeys.get":            {"view", "realtime_only", "date"},
	"journeys.door_side":      {"view", "visit"},
	"realtime_journeys.list":  {"bounds"},
	"realtime_journeys.get":   {"view", "path_format"},
	"service_alerts.stop":     {"view"},
	"service_alerts.matching": {"view"},
	"planner.plan":            {"count", "max_changes", "max_transfer_distance_metres", "max_journey_duration_minutes", "include_fares", "view", "datetime", "fare_age", "fare_cards"},
}

func rejectUnsupportedBrowserQuery(c *fiber.Ctx, operationID string) error {
	allowed, ok := browserQueryParameters[operationID]
	if !ok {
		return fmt.Errorf("transport operation is not available on browser transport")
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		allowedSet[name] = struct{}{}
	}
	var unsupported string
	c.Context().QueryArgs().VisitAll(func(key, _ []byte) {
		name := strings.ToLower(string(key))
		if _, ok := allowedSet[name]; !ok && unsupported == "" {
			unsupported = string(key)
		}
	})
	if unsupported != "" {
		return fmt.Errorf("query parameter %s is not available on browser transport", unsupported)
	}
	return nil
}

func validateBrowserTransportTypes(c *fiber.Ctx, names ...string) error {
	count := 0
	for _, name := range names {
		for _, value := range c.Context().QueryArgs().PeekMulti(name) {
			for _, transportType := range strings.Split(string(value), ",") {
				transportType = strings.TrimSpace(transportType)
				if transportType == "" || utf8.RuneCountInString(transportType) > 32 {
					return fmt.Errorf("transport types must contain 1 to 32 characters")
				}
				count++
			}
		}
	}
	if count > 10 {
		return fmt.Errorf("at most 10 transport types may be selected")
	}
	return nil
}

func validateBrowserSpatialQuery(c *fiber.Ctx, allowPoint bool) error {
	args := c.Context().QueryArgs()
	boundsValue := c.Query("bounds")
	pointValue := c.Query("point")
	if (boundsValue == "") == (pointValue == "") {
		return fmt.Errorf("exactly one bounds or point filter is required")
	}
	if pointValue != "" {
		if !allowPoint {
			return fmt.Errorf("point is not supported for this operation")
		}
		coordinates, err := parseBrowserCoordinates(pointValue, 2)
		if err != nil || coordinates[0] < -180 || coordinates[0] > 180 || coordinates[1] < -90 || coordinates[1] > 90 {
			return fmt.Errorf("point must contain valid longitude and latitude coordinates")
		}
		return nil
	}
	if !args.Has("bounds") {
		return fmt.Errorf("bounds is required")
	}
	coordinates, err := parseBrowserCoordinates(boundsValue, 4)
	if err != nil || coordinates[0] < -180 || coordinates[0] > 180 || coordinates[2] < -180 || coordinates[2] > 180 ||
		coordinates[1] < -90 || coordinates[1] > 90 || coordinates[3] < -90 || coordinates[3] > 90 ||
		coordinates[0] >= coordinates[2] || coordinates[1] >= coordinates[3] {
		return fmt.Errorf("bounds must be a valid map rectangle")
	}
	return nil
}

func parseBrowserCoordinates(value string, count int) ([]float64, error) {
	parts := strings.Split(value, ",")
	if len(parts) != count {
		return nil, fmt.Errorf("expected %d coordinates", count)
	}
	coordinates := make([]float64, count)
	for i, part := range parts {
		coordinate, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil || math.IsInf(coordinate, 0) || math.IsNaN(coordinate) {
			return nil, fmt.Errorf("coordinate is not a finite number")
		}
		coordinates[i] = coordinate
	}
	return coordinates, nil
}

func validateBrowserPlannerQuery(c *fiber.Ctx) error {
	args := c.Context().QueryArgs()
	allowed := map[string]struct{}{
		"count": {}, "max_changes": {}, "max_transfer_distance_metres": {},
		"max_journey_duration_minutes": {}, "include_fares": {}, "view": {},
		"datetime": {}, "fare_age": {}, "fare_cards": {},
	}
	var unsupported string
	args.VisitAll(func(key, _ []byte) {
		if _, ok := allowed[strings.ToLower(string(key))]; !ok && unsupported == "" {
			unsupported = string(key)
		}
	})
	if unsupported != "" {
		return fmt.Errorf("planner parameter %s is not available on browser transport", unsupported)
	}
	if err := validateView(c, "web"); err != nil {
		return err
	}
	for _, endpoint := range []string{"origin", "destination"} {
		value, ok := pathParameter(c.Path(), "/core/planner/{origin}/{destination}", endpoint)
		if !ok {
			return fmt.Errorf("%s is missing", endpoint)
		}
		if err := validateEncodedPlannerEndpoint(value); err != nil {
			return fmt.Errorf("%s: %w", endpoint, err)
		}
	}
	if _, err := boundedIntQueryDefault(c, "count", 5, 1, 8); err != nil {
		return err
	}
	if _, err := boundedIntQueryDefault(c, "max_changes", 3, 0, 4); err != nil {
		return err
	}
	if _, err := boundedIntQueryDefault(c, "max_transfer_distance_metres", 1000, 250, 2000); err != nil {
		return err
	}
	if _, err := boundedIntQueryDefault(c, "max_journey_duration_minutes", 720, 1, 720); err != nil {
		return err
	}
	if args.Has("fare_age") {
		if _, err := boundedIntQuery(c, "fare_age", 0, 120); err != nil {
			return err
		}
	}
	if args.Has("fare_cards") && len(c.Query("fare_cards")) > 2048 {
		return fmt.Errorf("fare_cards must be at most 2048 characters")
	}
	if args.Has("include_fares") {
		if _, err := strconv.ParseBool(c.Query("include_fares")); err != nil {
			return fmt.Errorf("include_fares must be a boolean")
		}
	}
	return validateBrowserDateTime(c)
}

func boundedIntQuery(c *fiber.Ctx, name string, minimum, maximum int) (int, error) {
	parsed, err := strconv.Atoi(c.Query(name))
	if err != nil || parsed < minimum || parsed > maximum {
		return 0, fmt.Errorf("%s must be between %d and %d", name, minimum, maximum)
	}
	return parsed, nil
}

func boundedIntQueryDefault(c *fiber.Ctx, name string, fallback, minimum, maximum int) (int, error) {
	if !c.Context().QueryArgs().Has(name) {
		return fallback, nil
	}
	return boundedIntQuery(c, name, minimum, maximum)
}

func validateBrowserDateTime(c *fiber.Ctx) error {
	if !c.Context().QueryArgs().Has("datetime") {
		return nil
	}
	if _, err := time.Parse(time.RFC3339, c.Query("datetime")); err != nil {
		return fmt.Errorf("datetime must be an RFC3339 timestamp")
	}
	return nil
}

var browserGroupLimits = map[string]groupPolicy{
	"lookups":  {Rate: 60, Burst: 6},
	"boards":   {Rate: 24, Burst: 3},
	"realtime": {Rate: 24, Burst: 3},
	"planner":  {Rate: 6, Burst: 2},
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
