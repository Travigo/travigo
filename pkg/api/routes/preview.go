package routes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"html/template"
	"net/url"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/travigo/travigo/pkg/developerapi"
	"github.com/travigo/travigo/pkg/preview"
	"github.com/travigo/travigo/pkg/redis_client"
	"golang.org/x/sync/singleflight"
)

const previewOrigin = "https://travigo.app"
const previewAPI = "https://api.travigo.app/core/preview/"

var tags = template.Must(template.New("preview").Parse(`
<meta property="og:site_name" content="Travigo">
<meta property="og:type" content="website">
<meta property="og:title" content="{{.Title}}">
<meta property="og:description" content="{{.Description}}">
<meta property="og:url" content="{{.URL}}">
<meta property="og:image" content="{{.Image}}">
<meta property="og:image:width" content="1200">
<meta property="og:image:height" content="630">
<meta property="og:image:alt" content="{{.Title}} · {{.Description}}">
<meta name="twitter:card" content="summary_large_image">
`))
var previewFlight singleflight.Group
var previewSlots = make(chan struct{}, 4)
var defaultCard = preview.Card{Title: "Travigo", Kind: "Public transport", Subtitle: "Live departures, journeys and timetables"}

var previewOperations = map[string]string{
	"journeys": "journeys.get", "operators": "operators.get", "operator_groups": "operator_groups.get",
	"services": "services.get", "stops": "stops.departures", "planner": "planner.plan",
}

func previewPath(raw string) (string, string, url.Values, bool) {
	u, err := url.ParseRequestURI(raw)
	if err != nil || len(raw) > 4096 || u.IsAbs() {
		return "", "", nil, false
	}
	// Split the escaped path so that an encoded slash belongs to the ID.
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	kind, segment, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if kind == "operators" && strings.HasPrefix(segment, "group/") {
		kind = "operator_groups"
		segment = strings.TrimPrefix(segment, "group/")
	}
	if strings.Contains(segment, "/") {
		return "", "", nil, false
	}
	id, err := url.PathUnescape(segment)
	if err != nil {
		return "", "", nil, false
	}
	q := u.Query()
	keys := []string{}
	switch kind {
	case "journeys":
		keys = []string{"date", "schedule", "board", "alight", "from", "to", "alert"}
	case "stops":
		keys = []string{"board", "datetime", "alert"}
	case "services", "operators", "operator_groups":
	case "planner":
		if id != "search" || q.Get("originType") == "location" || q.Get("destinationType") == "location" {
			return "", "", nil, false
		}
		keys = []string{"origin", "destination", "datetime", "timeMode", "maxChanges", "maxWalking", "exclude", "readyAfter", "returnDatetime", "returnMode"}
		for _, k := range []string{"origin", "destination"} {
			if _, coordinate, err := parsePlannerCoordinate(q.Get(k)); coordinate || err != nil || q.Get(k) == "" {
				return "", "", nil, false
			}
		}
	default:
		return "", "", nil, false
	}
	if id == "" || len(id) > 512 || strings.ContainsAny(id, "\r\n\x00") {
		return "", "", nil, false
	}
	clean := url.Values{}
	for _, k := range keys {
		if v := q.Get(k); v != "" && len(v) <= 512 {
			clean.Set(k, v)
		}
	}
	return kind, id, clean, true
}

func digest(v []byte) string { return fmt.Sprintf("%x", sha256.Sum256(v))[:32] }
func PreviewMeta(c *fiber.Ctx) error {
	raw := c.Get("X-Travigo-URI")
	kind, id, q, ok := previewPath(raw)
	if !ok {
		return fiber.ErrNotFound
	}
	u, _ := url.ParseRequestURI(raw)
	bucket := u.Query().Get("share")
	prefix := "/" + kind + "/"
	if kind == "operator_groups" {
		prefix = "/operators/group/"
	}
	u.Path = prefix + id
	u.RawPath = prefix + url.PathEscape(id)
	u.RawQuery = q.Encode()
	key := "preview:v3:page:" + digest([]byte(u.RequestURI()))
	ctx, cancel := context.WithTimeout(c.UserContext(), 2200*time.Millisecond)
	defer cancel()
	c.SetUserContext(ctx)
	value, err, _ := previewFlight.Do(key, func() (any, error) {
		if b, e := redis_client.Client.Get(ctx, key).Bytes(); e == nil {
			return b, nil
		}
		select {
		case previewSlots <- struct{}{}:
			defer func() { <-previewSlots }()
		default:
			return nil, fiber.ErrServiceUnavailable
		}
		release, err := developerapi.AdmitPreview(c, previewOperations[kind])
		if err != nil {
			return nil, err
		}
		defer release()
		card, ttl := publicCard(c, kind, id, q, time.Now())
		if ctx.Err() != nil {
			return nil, fiber.ErrServiceUnavailable
		}
		if card.Title == "" {
			return nil, fiber.ErrNotFound
		}
		b, e := json.Marshal(card)
		if e != nil {
			return nil, e
		}
		// Keep the exact snapshot around for delayed image fetches, independent of page TTL.
		_, e = redis_client.Client.Pipelined(ctx, func(p redis.Pipeliner) error {
			p.Set(ctx, "preview:v2:card:"+digest(b), b, ttl+24*time.Hour)
			p.Set(ctx, key, b, ttl)
			return nil
		})
		return b, e
	})
	if err != nil {
		if _, ok := err.(*fiber.Error); ok {
			return err
		}
		return fiber.ErrServiceUnavailable
	}
	b := value.([]byte)
	var card preview.Card
	if json.Unmarshal(b, &card) != nil {
		return fiber.ErrServiceUnavailable
	}
	if share := bucket; len(share) == 12 {
		if _, e := time.Parse("200601021504", share); e == nil {
			q.Set("share", share)
		}
	}
	u.RawQuery = q.Encode()
	var buf bytes.Buffer
	err = tags.Execute(&buf, fiber.Map{"Title": card.Title, "Description": card.Description(), "URL": previewOrigin + u.RequestURI(), "Image": previewAPI + "image.png?v=" + digest(b)})
	if err != nil {
		return err
	}
	c.Set("Cache-Control", "no-store")
	c.Type("html", "utf-8")
	return c.Send(buf.Bytes())
}

func PreviewImage(c *fiber.Ctx) error {
	version := c.Query("v", "default")
	if version != "default" && (len(version) != 32 || strings.Trim(version, "0123456789abcdef") != "") {
		return fiber.ErrNotFound
	}
	ctx := c.UserContext()
	key := "preview:v2:png:" + version
	data, err, _ := previewFlight.Do(key, func() (any, error) {
		if b, e := redis_client.Client.Get(ctx, key).Bytes(); e == nil {
			return b, nil
		}
		card := defaultCard
		if version != "default" {
			b, e := redis_client.Client.Get(ctx, "preview:v2:card:"+version).Bytes()
			if e != nil || json.Unmarshal(b, &card) != nil {
				return nil, fiber.ErrNotFound
			}
		}
		select {
		case previewSlots <- struct{}{}:
			defer func() { <-previewSlots }()
		default:
			return nil, fiber.ErrServiceUnavailable
		}
		b, e := card.PNG()
		if e == nil {
			redis_client.Client.Set(ctx, key, b, 15*time.Minute)
		}
		return b, e
	})
	if err == fiber.ErrNotFound {
		// A chat client may re-fetch an old image after the snapshot has expired.
		c.Set("Cache-Control", "no-store")
		return c.Redirect(previewAPI+"image.png", fiber.StatusFound)
	}
	if err != nil {
		return err
	}
	c.Set("Cache-Control", "public, max-age=86400")
	c.Type("png")
	return c.Send(data.([]byte))
}
