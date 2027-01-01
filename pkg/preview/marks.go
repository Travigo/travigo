package preview

import (
	"bytes"
	"embed"
	"image"
	"image/draw"
	"image/png"
	"strings"

	xdraw "golang.org/x/image/draw"
)

//go:embed marks/*.png
var files embed.FS

var marks = func() map[string]image.Image {
	out := map[string]image.Image{}
	entries, err := files.ReadDir("marks")
	if err != nil {
		panic(err)
	}
	for _, entry := range entries {
		b, err := files.ReadFile("marks/" + entry.Name())
		if err != nil {
			panic(err)
		}
		im, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			panic(err)
		}
		out[strings.TrimSuffix(entry.Name(), ".png")] = im
	}
	return out
}()

// OperatorMark accepts both canonical IDs and the aliases used by services.
func OperatorMark(refs ...string) string {
	for _, ref := range refs {
		switch ref {
		case "gb-noc-SCCM", "gb-nocid-135840":
			return "stagecoach"
		case "gb-noc-WHIP", "gb-nocid-138048":
			return "whippet"
		case "gb-toc-GN", "gb-toc-TL":
			return "thameslink"
		}
	}
	return ""
}

// NetworkMark only accepts known WebUI icons, never arbitrary feed URLs.
func NetworkMark(icon string) string {
	switch icon {
	case "/icons/national-rail.svg", "/icons/tfl-roundel-underground.svg", "/icons/tfl-roundel-overground.svg", "/icons/tfl-roundel-elizabeth-line.svg", "/icons/tfl-roundel-dlr.svg", "/icons/tynewearmetro.svg":
		return strings.TrimSuffix(strings.TrimPrefix(icon, "/icons/"), ".svg")
	case "/icons/eurostar.webp":
		return "eurostar"
	}
	return ""
}

func (p canvas) mark(name string, x, cy, maxW, maxH int) int {
	im := marks[name]
	if im == nil {
		return 0
	}
	b := im.Bounds()
	w := min(maxW, maxH*b.Dx()/b.Dy())
	h := w * b.Dy() / b.Dx()
	y := cy - h/2
	xdraw.CatmullRom.Scale(p, image.Rect(x, y, x+w, y+h), im, b, draw.Over, nil)
	return w + 22
}
