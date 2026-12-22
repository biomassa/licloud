package tray

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"

	"github.com/biomassa/licloud/internal/daemon"
)

const iconSize = 48

type pt struct{ x, y float64 }

func circle(p pt, x, y, r float64) float64 { return math.Hypot(p.x-x, p.y-y) - r }

// line is the distance to a stroke with round ends.
func line(p pt, x1, y1, x2, y2, w float64) float64 {
	dx, dy := x2-x1, y2-y1
	t := max(0, min(1, ((p.x-x1)*dx+(p.y-y1)*dy)/(dx*dx+dy*dy)))
	return math.Hypot(p.x-x1-t*dx, p.y-y1-t*dy) - w/2
}

// cloud and the marks use a 24x24 grid.
func cloud(p pt) float64 {
	d := min(circle(p, 7, 14.5, 5), circle(p, 12.5, 10, 6.3), circle(p, 18, 14.7, 4.8))
	return min(d, line(p, 7, 17, 18, 17, 5))
}

func mark(m daemon.Mode, p pt) float64 {
	const w = 2.1
	switch m {
	case daemon.Idle:
		return min(line(p, 8.6, 13.2, 11.4, 16, w), line(p, 11.4, 16, 16.4, 10.4, w))
	case daemon.Syncing:
		return min(line(p, 12.5, 9.2, 12.5, 16.6, w), line(p, 12.5, 9.2, 9.4, 12.3, w), line(p, 12.5, 9.2, 15.6, 12.3, w))
	case daemon.Paused:
		return min(line(p, 10.6, 10, 10.6, 16, w), line(p, 14.4, 10, 14.4, 16, w))
	case daemon.Question, daemon.Problem:
		return min(line(p, 12.5, 8.4, 12.5, 13, w), circle(p, 12.5, 16.6, 1.35))
	}
	return math.Inf(1)
}

// Icon draws the tray icon as a PNG: a cloud in one colour, with the mark cut
// out of it. Signed out and offline show a struck-through cloud.
func Icon(m daemon.Mode, dark bool) []byte {
	c := color.NRGBA{0x2e, 0x2e, 0x2e, 0}
	if dark {
		c = color.NRGBA{0xf2, 0xf2, 0xf2, 0}
	}
	const scale = 24.0 / iconSize
	img := image.NewNRGBA(image.Rect(0, 0, iconSize, iconSize))
	cover := func(d float64) float64 { return max(0, min(1, 0.5-d/scale)) }
	for y := range iconSize {
		for x := range iconSize {
			p := pt{(float64(x) + 0.5) * scale, (float64(y) + 0.5) * scale}
			a := cover(cloud(p))
			if m == daemon.SignedOut || m == daemon.Offline {
				strike := func(w float64) float64 { return cover(line(p, 4, 3.5, 20.5, 20, w)) }
				a = max(a*(1-strike(5.4)), strike(2))
			} else {
				a *= 1 - cover(mark(m, p))
			}
			c.A = uint8(math.Round(a * 255))
			img.SetNRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}
