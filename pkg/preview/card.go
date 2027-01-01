// Package preview draws public transport link cards without a browser or external assets.
package preview

import (
	"bytes"
	_ "embed"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"strconv"
	"strings"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

type Card struct {
	Kind, Title, Subtitle, Stamp, Colour      string
	Mode, Service, Operator, Body, Tone, Mark string
	ShowProgress                              bool
	Progress                                  float64
	Rows                                      []Row
}
type Row struct{ Label, Text, Detail, Service, Colour, Day string }

func join(parts ...string) string {
	var out []string
	for _, s := range parts {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, " · ")
}
func (c Card) Description() string {
	parts := []string{c.Operator, c.Subtitle}
	if c.Service != c.Operator {
		parts = append(parts, c.Service)
	}
	parts = append(parts, c.Body)
	for _, r := range c.Rows {
		parts = append(parts, strings.Join(strings.Fields(strings.Join([]string{r.Day, r.Label, r.Service, r.Text, r.Detail}, " ")), " "))
	}
	return join(append(parts, c.Stamp)...)
}

// Static instances of the WebUI's Inter and a subset of Material Symbols Outlined.
//
//go:embed Inter-500.ttf
var mediumData []byte

//go:embed Inter-700.ttf
var boldData []byte

//go:embed symbols.ttf
var symbolsData []byte

//go:embed logo.png
var logoData []byte
var (
	logo, _    = png.Decode(bytes.NewReader(logoData))
	medium, _  = opentype.Parse(mediumData)
	bold, _    = opentype.Parse(boldData)
	symbols, _ = opentype.Parse(symbolsData)
	white      = rgb(0xffffff)
	paper      = rgb(0xf7f7fc)
	ink        = rgb(0x26273c)
	muted      = rgb(0x606378)
	brand      = rgb(0x696aad)
	purple     = rgb(0x55568f)
	pale       = rgb(0xeeeffa)
	line       = rgb(0xe8e9f2)
	pink       = rgb(0xeb6ea5)
	amber      = rgb(0x934807)
	red        = rgb(0xad293a)
)

func rgb(n uint64) color.RGBA { return color.RGBA{byte(n >> 16), byte(n >> 8), byte(n), 255} }
func accent(s string) color.RGBA {
	s = strings.TrimPrefix(s, "#")
	if len(s) == 3 {
		s = s[:1] + s[:1] + s[1:2] + s[1:2] + s[2:] + s[2:]
	}
	if len(s) == 6 {
		if n, e := strconv.ParseUint(s, 16, 24); e == nil {
			return rgb(n)
		}
	}
	return brand
}
func foreground(bg color.RGBA) color.RGBA {
	linear := func(v uint8) float64 {
		x := float64(v) / 255
		if x <= 0.04045 {
			return x / 12.92
		}
		return math.Pow((x+0.055)/1.055, 2.4)
	}
	if .2126*linear(bg.R)+.7152*linear(bg.G)+.0722*linear(bg.B) > .179 {
		return rgb(0x101020)
	}
	return white
}

type canvas struct{ *image.RGBA }

func (p canvas) rect(x, y, w, h int, c color.RGBA) {
	draw.Draw(p, image.Rect(x, y, x+w, y+h), image.NewUniform(c), image.Point{}, draw.Src)
}
func (p canvas) round(x, y, w, h, r int, c color.RGBA) {
	for i := 0; i < h; i++ {
		dy := max(0, r-1-min(i, h-1-i))
		inset := r - int(math.Round(math.Sqrt(float64(r*r-dy*dy))))
		p.rect(x+inset, y+i, w-2*inset, 1, c)
	}
}
func (p canvas) dot(x, y, r int, c color.RGBA) { p.round(x-r, y-r, 2*r, 2*r, r, c) }
func face(f *opentype.Font, size int) font.Face {
	v, err := opentype.NewFace(f, &opentype.FaceOptions{Size: float64(size), DPI: 72})
	if err != nil {
		panic(err)
	}
	return v
}
func width(s string, f *opentype.Font, size int) int {
	v := face(f, size)
	defer v.Close()
	return font.MeasureString(v, s).Ceil()
}

// Negative x anchors text at the right edge.
func (p canvas) text(x, y, size, w int, s string, f *opentype.Font, c color.RGBA) {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" || w <= 0 {
		return
	}
	v := face(f, size)
	defer v.Close()
	if n := font.MeasureString(v, s).Ceil(); n > w {
		v = face(f, max(size*3/4, size*w/n))
		defer v.Close()
		if font.MeasureString(v, s).Ceil() > w {
			limit := fixed.I(w) - font.MeasureString(v, "…")
			var length fixed.Int26_6
			for i, r := range s {
				a, _ := v.GlyphAdvance(r)
				length += a
				if length > limit {
					s = s[:i] + "…"
					break
				}
			}
		}
	}
	if x < 0 {
		x = -x - font.MeasureString(v, s).Ceil()
	}
	d := font.Drawer{Dst: p, Src: image.NewUniform(c), Face: v, Dot: fixed.P(x, y)}
	d.DrawString(s)
}
func (p canvas) wrap(x, y, size, w, leading, lines int, s string, f *opentype.Font, c color.RGBA) {
	words := strings.Fields(s)
	v := face(f, size)
	defer v.Close()
	for len(words) > 0 && lines > 0 {
		n := 1
		if lines == 1 {
			n = len(words)
		} else {
			for n < len(words) && font.MeasureString(v, strings.Join(words[:n+1], " ")).Ceil() <= w {
				n++
			}
		}
		p.text(x, y, size, w, strings.Join(words[:n], " "), f, c)
		words = words[n:]
		y += leading
		lines--
	}
}
func (p canvas) badge(x, y, w, h int, s string, bg color.RGBA) {
	p.round(x, y, w, h, h/3, bg)
	// Stack long names at a word boundary before reducing the type size.
	if h >= 90 && width(s, bold, 40) > w-26 {
		if a, b := badgeLines(s); b != "" {
			for i, line := range []string{a, b} {
				size := min(40, (h-8)/2)
				tw := min(w-22, width(line, bold, size))
				p.text(x+(w-tw)/2, y+h/2-size/5+i*(size+3), size, w-22, line, bold, foreground(bg))
			}
			return
		}
	}
	size := min(h*3/5, 52)
	size = max(29, min(size, size*(w-26)/max(1, width(s, bold, size))))
	tw := min(w-26, width(s, bold, size))
	p.text(x+(w-tw)/2, y+h/2+size*35/100, size, w-26, s, bold, foreground(bg))
}
func icon(mode string) string {
	switch mode {
	case "Rail":
		return "\ue570"
	case "Tram", "Metro":
		return "\ue56f"
	case "Bus", "Coach", "TaxiBus":
		return "\ue530"
	case "Ferry":
		return "\ue532"
	default:
		return "\ue55f"
	}
}
func short(s string) string {
	for _, suffix := range []string{" Underground Station", " Rail Station"} {
		s = strings.TrimSuffix(s, suffix)
	}
	return s
}

func (c Card) PNG() ([]byte, error) {
	p := canvas{image.NewRGBA(image.Rect(0, 0, 1200, 630))}
	p.rect(0, 0, 1200, 630, paper)
	xdraw.CatmullRom.Scale(p, image.Rect(48, 15, 118, 85), logo, logo.Bounds(), draw.Over, nil)
	p.text(132, 67, 48, 270, "Travigo", bold, purple)
	p.text(-1148, 63, 35, 745, c.Stamp, medium, muted)
	p.round(30, 105, 1140, 504, 58, line)
	p.round(30, 98, 1140, 504, 58, rgb(0xdedfec))
	p.round(33, 101, 1134, 498, 55, white)
	switch {
	case c.Kind == "Journey" && len(c.Rows) == 3:
		p.journey(c)
	case c.Kind == "Arrivals" || c.Kind == "Departures":
		p.board(c)
	case c.Kind == "Service update":
		p.alert(c)
	case c.Kind == "Service" || c.Kind == "Operator" || c.Kind == "Operator group":
		p.identity(c)
	default:
		p.plan(c)
	}
	var buf bytes.Buffer
	err := png.Encode(&buf, p)
	return buf.Bytes(), err
}

func badgeLines(s string) (string, string) {
	words := strings.Fields(s)
	if len(words) > 12 {
		return s, ""
	}
	best := len(words)
	widest := width(s, bold, 40)
	for i := 1; i < len(words); i++ {
		n := max(width(strings.Join(words[:i], " "), bold, 40), width(strings.Join(words[i:], " "), bold, 40))
		if n < widest {
			best, widest = i, n
		}
	}
	return strings.Join(words[:best], " "), strings.Join(words[best:], " ")
}
