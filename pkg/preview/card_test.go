package preview

import (
	"bytes"
	"image/png"
	"strings"
	"testing"
)

func TestCardLayouts(t *testing.T) {
	for _, c := range []Card{
		{Kind: "Service update", Title: "Minor delays", Body: "Expect delays between Moor Park and Watford.", Service: "Metropolitan", Colour: "#9B0058"},
		{Kind: "Journey", Mode: "Bus", Rows: []Row{{Label: "06:50", Text: "Hospital Outpatients"}, {Text: "Cancelled"}, {Label: "08:01", Text: "Bus Station"}}},
		{Kind: "Service", Title: "13A", Rows: []Row{{Label: "From", Text: "Jaywick Road"}, {Label: "To", Text: "Drummer St Bus Station"}}},
		{Kind: "Operator", Title: "Stagecoach East", Rows: []Row{{Service: "13A"}}},
		{Kind: "Journey planner", Title: "Cambridge → London Kings Cross"},
		{Kind: "Public transport"},
	} {
		t.Run(c.Kind, func(t *testing.T) {
			data, err := c.PNG()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := png.DecodeConfig(bytes.NewReader(data))
			if err != nil || cfg.Width != 1200 || cfg.Height != 630 {
				t.Fatalf("invalid card: %+v %v", cfg, err)
			}
		})
	}
}

func TestServiceColours(t *testing.T) {
	if accent("#abc") != accent("AABBCC") || accent("invalid") != brand || foreground(accent("#FFC80A")) == white || foreground(accent("#16283F")) != white {
		t.Fatal("unexpected service badge colours")
	}
}

func TestBadgeLines(t *testing.T) {
	for _, pair := range [][2]string{{"Great", "Northern"}, {"Greater", "Anglia"}, {"Thameslink", ""}} {
		a, b := badgeLines(strings.TrimSpace(pair[0] + " " + pair[1]))
		if a != pair[0] || b != pair[1] {
			t.Fatalf("%q %q", a, b)
		}
	}
}
func TestPreviewMarks(t *testing.T) {
	for _, id := range []string{"gb-nocid-135840", "gb-noc-WHIP", "gb-toc-GN"} {
		if marks[OperatorMark(id)] == nil {
			t.Fatal(id)
		}
	}
	if OperatorMark("unknown") != "" || NetworkMark("https://example.com/logo.png") != "" {
		t.Fatal("unexpected mark")
	}
}

func TestDescription(t *testing.T) {
	board := Card{Kind: "Arrivals", Subtitle: "Arrivals · Fri 1 Jan 2027", Rows: []Row{{Label: "15:52", Service: "Great Northern", Text: "Cambridge Rail Station", Detail: "Delayed"}}}
	if got := board.Description(); got != "On Fri 1 Jan 2027, the 15:52 Great Northern service from Cambridge is delayed." {
		t.Fatal(got)
	}
	alert := Card{Kind: "Service update", Body: strings.Repeat("Déviation sur la ligne. ", 20)}
	if got := alert.Description(); len([]rune(got)) > 160 || !strings.HasSuffix(got, "…") || strings.Contains(got, "�") {
		t.Fatal(got)
	}
}
