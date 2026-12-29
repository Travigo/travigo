package gtfsjp

import (
	"strings"
	"testing"
)

func reviewedCatalog() Catalog {
	var c Catalog
	for key, item := range reviewed {
		org, id, _ := strings.Cut(key, "/")
		f := Feed{Organization: org, ID: id, Publisher: item.publisher, Website: "https://" + item.domain, License: "CC BY 4.0"}
		if item.coverage != scheduleOnly {
			f.Realtime.Trips = "https://example.org/" + key + "/trips"
			f.Realtime.Positions = "https://example.org/" + key + "/positions"
		}
		if item.coverage == pairedWithAlerts {
			f.Realtime.Alerts = "https://example.org/" + key + "/alerts"
		}
		c.Body = append(c.Body, f)
	}
	return c
}

func TestReviewedFeeds(t *testing.T) {
	c := reviewedCatalog()
	c.Body = append(c.Body, Feed{Organization: "unreviewed", ID: "communitybus"})
	b, err := c.Generate(map[string]string{"other": ""}, false)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, "unreviewed") || strings.Count(s, "format: gtfs-schedule") != len(reviewed) {
		t.Fatal("expected only reviewed organization/feed pairs")
	}
	for _, mode := range []string{"bus", "tram"} {
		if strings.Count(s, "linkeddataset: jp-gtfs-data-schedule-toyama-chitetsu-"+mode+"\n") < 2 {
			t.Errorf("missing realtime links for %s", mode)
		}
	}
	if strings.Count(s, "locationonly:") != strings.Count(s, "identifier: vehicle-positions-") {
		t.Error("expected location-only positions alongside trip updates")
	}
}

func TestUnverifiedRealtimeIsNotGenerated(t *testing.T) {
	c := reviewedCatalog()
	for i, f := range c.Body {
		key := f.key()
		if reviewed[key].coverage == pairedWithoutAlerts || reviewed[key].coverage == scheduleOnlyWithUnverifiedRealtime {
			c.Body[i].Realtime.Alerts = "https://example.org/" + key + "/alerts"
		}
	}
	b, err := c.Generate(map[string]string{"other": ""}, false)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for key, item := range reviewed {
		switch item.coverage {
		case pairedWithoutAlerts:
			if !strings.Contains(s, "https://example.org/"+key+"/trips") ||
				!strings.Contains(s, "https://example.org/"+key+"/positions") ||
				strings.Contains(s, "https://example.org/"+key+"/alerts") {
				t.Errorf("unexpected realtime coverage for %s", key)
			}
		case scheduleOnlyWithUnverifiedRealtime:
			if strings.Contains(s, "https://example.org/"+key+"/") {
				t.Errorf("unverified realtime emitted for %s", key)
			}
		}
	}
}

func TestRegionalOperatorOverlap(t *testing.T) {
	if !HasPublisher("豊橋鉄道株式会社", "") || !HasPublisher("other", "https://www.toyotetsu.jp/") {
		t.Fatal("Toyohashi operators must be recognised by name and website")
	}
	if !HasPublisher("新潟交通(株)", "") || !HasPublisher("other", "https://www.hiroden.co.jp/bus/") {
		t.Fatal("ODPT must check regional operator names and websites")
	}
	c := reviewedCatalog()
	c.Body[0].Website = "https://www.okayama-kido.co.jp/tramway/"
	if b, err := c.Generate(map[string]string{"other": ""}, false); err == nil || !strings.Contains(err.Error(), "regional feed") || b != nil {
		t.Fatalf("expected regional overlap to block generation, got %v", err)
	}
}

func TestReviewBeforeRegenerating(t *testing.T) {
	if !HasPublisher("株式会社 富山地方鉄道", "") || !HasPublisher("other", "https://www.chitetsu.co.jp/") || HasPublisher("other", "") {
		t.Fatal("ODPT publisher check")
	}
	for _, tc := range []struct {
		name                  string
		change                func(*Catalog)
		publisher, site, want string
	}{
		{"publisher", nil, "株式会社 富山地方鉄道", "", "overlap"},
		{"site", func(c *Catalog) { c.Body[0].Website = "https://www.example.jp/service" }, "other", "http://example.jp/", "overlap"},
		{"missing", func(c *Catalog) { c.Body = c.Body[1:] }, "other", "", "missing"},
		{"duplicate", func(c *Catalog) { c.Body = append(c.Body, c.Body[0]) }, "other", "", "duplicate"},
		{"realtime", func(c *Catalog) {
			for i, f := range c.Body {
				if reviewed[f.key()].coverage == paired && f.Realtime.Trips != "" {
					c.Body[i].Realtime.Positions = ""
					return
				}
			}
		}, "other", "", "coverage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := reviewedCatalog()
			if tc.change != nil {
				tc.change(&c)
			}
			if b, err := c.Generate(map[string]string{tc.publisher: tc.site}, false); err == nil || !strings.Contains(err.Error(), tc.want) || b != nil {
				t.Fatalf("expected %s, got %v", tc.want, err)
			}
		})
	}
}
