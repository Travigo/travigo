package preview

import (
	"cmp"
	"strings"
)

func (p canvas) journey(c Card) {
	a, status, b := c.Rows[0], c.Rows[1], c.Rows[2]
	op, details := c.Operator, c.Subtitle
	service := cmp.Or(c.Service, op, c.Mode, "Journey")
	sw := min(445, width(status.Text, bold, 39)+54)
	offset := p.mark(c.Mark, 80, 175, 150, 84)
	w := min(1015-sw-offset, width(service, bold, 44)+52)
	p.badge(80+offset, 136, w, 78, service, accent(c.Colour))
	w += offset
	if space := 990 - sw - w; op != service && width(op, medium, 32) <= space {
		p.text(105+w, 190, 37, space, op, medium, muted)
	}
	fg, bg := purple, pale
	switch {
	case status.Text == "Cancelled":
		fg, bg = red, rgb(0xffe9ed)
	case strings.Contains(status.Text, "late"):
		fg, bg = amber, rgb(0xfff0da)
	case status.Text == "Expected on time" || status.Text == "Arrived" || status.Text == "Departed":
		fg, bg = rgb(0x087449), rgb(0xe3f7ed)
	}

	p.round(1120-sw, 137, sw, 76, 38, bg)
	p.text(1147-sw, 189, 39, sw-54, status.Text, bold, fg)
	p.text(78, 338, 106, 324, a.Label, bold, ink)
	p.text(-1122, 338, 106, 324, b.Label, bold, ink)
	p.rect(422, 292, 356, 12, line)
	x := 600
	if c.ShowProgress {
		x = 475 + int(250*min(1, max(0, c.Progress)))
		p.rect(422, 292, x-422, 12, brand)
	}
	for _, cx := range []int{422, 778} {
		p.dot(cx, 298, 19, brand)
		p.dot(cx, 298, 9, white)
	}
	p.dot(x, 298, 49, brand)
	p.text(x-33, 323, 66, 68, icon(c.Mode), symbols, white)
	p.wrap(80, 405, 52, 504, 56, 2, short(a.Text), bold, ink)
	p.wrap(-1120, 405, 52, 504, 56, 2, short(b.Text), bold, ink)
	p.text(80, 512, 39, 350, a.Detail, bold, purple)
	p.text(-1120, 512, 40, 680, status.Detail, bold, purple)
	p.text(80, 566, 37, 1040, details, medium, muted)
}

func (p canvas) board(c Card) {
	offset := p.mark(c.Mark, 80, 186, 119, 103)
	p.text(79+offset, 180, 61, 1040-offset, short(c.Title), bold, ink)
	p.text(81+offset, 233, 40, 1040-offset, c.Subtitle, medium, purple)
	rows := c.Rows[:min(3, len(c.Rows))]
	badgeWidth := 118
	for _, r := range rows {
		badgeWidth = max(badgeWidth, min(265, width(r.Service, bold, 44)+42))
	}
	for i, r := range rows {
		y := 254 + i*112
		p.rect(78, y, 1044, 3, line)
		x := 80
		if r.Service != "" {
			h := 74
			if width(r.Service, bold, 40) > badgeWidth-26 && strings.Contains(r.Service, " ") {
				h = 94
			}
			p.badge(x, y+58-h/2, badgeWidth, h, r.Service, accent(r.Colour))
			x += badgeWidth + 26
		}
		detail := strings.Replace(r.Detail, "Platform ", "Plat. ", 1)
		platform, direction, _ := strings.Cut(detail, " - ")
		sub := join(direction, r.Day)
		baseline := y + 74
		if sub != "" {
			baseline = y + 52
			p.text(x, y+94, 36, 575, sub, medium, muted)
		}
		p.text(x, baseline, 47, 932-x, short(r.Text), bold, ink)
		fg := muted
		if platform == "Cancelled" {
			fg = red
		} else if platform == "Delayed" {
			fg = amber
		}
		baseline = y + 76
		if platform != "" {
			baseline = y + 55
			p.text(-1120, y+97, 35, 173, platform, bold, fg)
		}
		p.text(-1120, baseline, 54, 173, r.Label, bold, ink)
	}
}

func (p canvas) alert(c Card) {
	glyph, fg, bg := "\ue002", amber, rgb(0xfff0da)
	if c.Tone == "severe" {
		fg, bg = red, rgb(0xffe9ed)
	} else if c.Tone == "info" {
		glyph, fg, bg = "\ue88e", purple, pale
	}
	p.dot(127, 187, 53, bg)
	p.text(92, 213, 70, 72, glyph, symbols, fg)
	w := 0
	if c.Service != "" {
		w = min(460, width(c.Service, bold, 42)+54)
		p.badge(1120-w, 147, w, 80, c.Service, accent(c.Colour))
	}
	p.text(204, 209, 65, 884-w, c.Title, bold, ink)
	p.text(80, 289, 43, 1040, short(c.Subtitle), medium, muted)
	p.wrap(80, 374, 46, 1040, 58, 4, c.Body, medium, ink)
}

func (p canvas) stops(a, b string, y int) {
	p.rect(108, y, 12, 139, brand)
	for i, name := range []string{a, b} {
		cy := y + 139*i
		p.dot(114, cy, 28, brand)
		p.dot(114, cy, 14, white)
		if i == 1 {
			p.dot(114, cy, 16, pink)
		}
		p.text(181, cy+22, 63, 940, short(name), bold, ink)
	}
}

func (p canvas) identity(c Card) {
	offset := p.mark(c.Mark, 80, 200, 215, 138)
	if c.Kind == "Service" {
		w := min(515, max(165, width(c.Title, bold, 52)+60))
		p.badge(80+offset, 146, w, 102, c.Title, accent(c.Colour))
		w += offset
		p.text(110+w, 187, 48, 1000-w, c.Subtitle, bold, ink)
		p.text(110+w, 238, 38, 1000-w, strings.TrimSpace(c.Mode+" service"), medium, muted)
		if len(c.Rows) == 2 && c.Rows[0].Label == "From" {
			p.stops(c.Rows[0].Text, c.Rows[1].Text, 337)
			return
		}
	} else {
		p.text(80+offset, 199, 69, 1040-offset, c.Title, bold, ink)
		label := c.Subtitle
		if c.Kind == "Operator" {
			label = strings.TrimSpace(label + " operator")
		}
		p.text(80+offset, 259, 42, 1040-offset, label, medium, muted)
	}
	chips := len(c.Rows) > 0
	for _, r := range c.Rows {
		chips = chips && r.Text == ""
	}
	if chips {
		p.text(80, 375, 39, 1040, "Example services", medium, purple)
		x := 80
		for _, r := range c.Rows[:min(3, len(c.Rows))] {
			w := min(320, max(152, width(r.Service, bold, 52)+66))
			p.badge(x, 409, w, 106, r.Service, accent(r.Colour))
			x += w + 26
		}
		return
	}
	for i, r := range c.Rows[:min(3, len(c.Rows))] {
		y := 301 + i*91
		x := 80
		if r.Service != "" {
			p.badge(x, y-9, 245, 90, r.Service, accent(r.Colour))
			x += 272
		}
		p.text(x, y+52, 45, 1120-x, r.Text, medium, ink)
	}
}

func (p canvas) plan(c Card) {
	if c.Kind == "Public transport" {
		p.text(80, 253, 80, 1040, "Plan your next trip", bold, ink)
		p.text(80, 329, 48, 1040, c.Subtitle, medium, muted)
		p.rect(190, 459, 820, 12, pale)
		for i, mode := range []string{"Bus", "Rail", "Metro", "Ferry"} {
			x := 190 + i*273
			p.dot(x, 465, 67, brand)
			p.text(x-42, 497, 84, 85, icon(mode), symbols, white)
		}
		return
	}
	a, b, ok := strings.Cut(c.Title, " → ")
	if !ok {
		a, b, ok = strings.Cut(c.Title, " ↔ ")
	}
	if len(c.Rows) == 0 && ok {
		p.text(80, 187, 46, 1040, c.Kind, bold, purple)
		p.stops(a, b, 282)
		p.text(80, 546, 42, 1040, c.Subtitle, medium, muted)
		return
	}
	title := c.Title
	if ok {
		title = short(a) + " → " + short(b)
		if c.Kind == "Return journey" {
			title = short(a) + " ↔ " + short(b)
		}
	}
	p.text(80, 188, 56, 1040, title, bold, ink)
	p.text(80, 253, 40, 1040, c.Subtitle, medium, purple)
	for i, r := range c.Rows[:min(3, len(c.Rows))] {
		y := 285 + i*96
		p.rect(80, y, 1040, 3, line)
		p.text(80, y+65, 45, 208, r.Label, bold, purple)
		p.text(309, y+65, 43, 811, r.Text, medium, ink)
	}
}
