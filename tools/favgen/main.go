// Command favgen renders the site favicon (web/favicon.ico).
//
// It is a build-time tool, kept in its own (dependency-free) module so the main
// service never depends on it. Run it from anywhere after changing the design:
//
//	cd tools/favgen && go run .
//
// It writes a multi-resolution web/favicon.ico (16, 32, 48 px, PNG-compressed)
// reproducing the brand mark from web/index.html: a dark cloud/"mutton"
// silhouette on the aqua->amber gradient tile. Re-embed by rebuilding the binary.
package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime"
)

// palette (mirrors :root in web/index.html)
var (
	v6  = color.NRGBA{0x46, 0xd6, 0xc5, 0xff} // aqua  (IPv6)
	v4  = color.NRGBA{0xf4, 0xb3, 0x4a, 0xff} // amber (IPv4)
	ink = color.NRGBA{0x08, 0x17, 0x1b, 0xff} // dark glyph
)

const ss = 4 // supersampling factor for antialiasing

// All geometry is expressed in a 24x24 design space (the SVG viewBox), then
// scaled to the target pixel size.
const design = 24.0

// cloudBody reports whether design-space point (x,y) is inside the solid cloud
// silhouette (top lobes + flat-bottomed body), excluding the legs. The mark is
// drawn as the *outline* of this shape (see onMark), matching the stroked SVG.
func cloudBody(x, y float64) bool {
	// Fluffy top lobes.
	type circ struct{ cx, cy, r float64 }
	for _, c := range []circ{
		{8.5, 9.6, 3.7}, {12.0, 8.2, 4.0}, {15.7, 9.6, 3.7},
		{17.6, 11.6, 2.9}, {6.4, 11.6, 2.9},
	} {
		if math.Hypot(x-c.cx, y-c.cy) <= c.r {
			return true
		}
	}
	// Flat-bottomed body (rounded rect) so it reads as a cloud, not a blob.
	return inRoundRect(x, y, 5.4, 10.3, 18.6, 14.3, 1.6)
}

// stroke half-width, in design units (the SVG uses stroke-width ~1.7 on 24px).
const halfStroke = 0.85

// onMark reports whether (x,y) should be inked: on the cloud's outline (within
// halfStroke of its boundary) or inside one of the two solid legs.
func onMark(x, y float64) bool {
	// Legs: short solid strokes under the body.
	for _, lx := range []float64{8.6, 15.4} {
		if inRoundRect(x, y, lx-halfStroke, 13.8, lx+halfStroke, 16.3, halfStroke*0.9) {
			return true
		}
	}
	// Outline: a point is on the stroke when the cloud boundary passes within
	// halfStroke of it — i.e. a neighbour at that radius lands on the other side.
	inside := cloudBody(x, y)
	const samples = 16
	for k := 0; k < samples; k++ {
		a := 2 * math.Pi * float64(k) / samples
		if cloudBody(x+halfStroke*math.Cos(a), y+halfStroke*math.Sin(a)) != inside {
			return true
		}
	}
	return false
}

func inRoundRect(x, y, x0, y0, x1, y1, r float64) bool {
	if x < x0 || x > x1 || y < y0 || y > y1 {
		return false
	}
	// clamp to the inner rect and measure the corner distance
	cx := math.Max(x0+r, math.Min(x, x1-r))
	cy := math.Max(y0+r, math.Min(y, y1-r))
	return math.Hypot(x-cx, y-cy) <= r
}

// renderSize draws one square icon of the given pixel size.
func renderSize(size int) *image.NRGBA {
	hi := size * ss
	buf := image.NewNRGBA(image.Rect(0, 0, hi, hi))
	tile := float64(hi)
	radius := tile * 0.28 // rounded-tile corner radius (matches .mark border-radius)
	for py := 0; py < hi; py++ {
		for px := 0; px < hi; px++ {
			fx, fy := float64(px)+0.5, float64(py)+0.5
			// outside the rounded tile -> transparent
			if !inRoundRectPx(fx, fy, tile, radius) {
				continue
			}
			// diagonal aqua->amber gradient (~150deg)
			t := (fx + fy) / (2 * tile)
			c := lerp(v6, v4, t)
			// dark cloud outline (+ legs) on top
			dx, dy := fx/float64(ss)/float64(size)*design, fy/float64(ss)/float64(size)*design
			if onMark(dx, dy) {
				c = ink
			}
			buf.SetNRGBA(px, py, c)
		}
	}
	return downsample(buf, size)
}

func inRoundRectPx(x, y, tile, r float64) bool {
	return inRoundRect(x, y, 0.5, 0.5, tile-0.5, tile-0.5, r)
}

func lerp(a, b color.NRGBA, t float64) color.NRGBA {
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	mix := func(u, v uint8) uint8 { return uint8(float64(u) + (float64(v)-float64(u))*t + 0.5) }
	return color.NRGBA{mix(a.R, b.R), mix(a.G, b.G), mix(a.B, b.B), 0xff}
}

// downsample box-averages the supersampled buffer down to size x size (AA).
func downsample(src *image.NRGBA, size int) *image.NRGBA {
	out := image.NewNRGBA(image.Rect(0, 0, size, size))
	n := float64(ss * ss)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var r, g, b, a float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					c := src.NRGBAAt(x*ss+sx, y*ss+sy)
					// premultiply so transparent edges don't darken
					af := float64(c.A) / 255
					r += float64(c.R) * af
					g += float64(c.G) * af
					b += float64(c.B) * af
					a += float64(c.A)
				}
			}
			aAvg := a / n
			if aAvg < 0.5 {
				continue
			}
			af := aAvg / 255
			out.SetNRGBA(x, y, color.NRGBA{
				uint8(r/n/af + 0.5), uint8(g/n/af + 0.5), uint8(b/n/af + 0.5), uint8(aAvg + 0.5),
			})
		}
	}
	return out
}

func main() {
	_, self, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(self), "..", "..")
	out := filepath.Join(root, "web", "favicon.ico")

	sizes := []int{16, 32, 48}
	var pngs [][]byte
	for _, s := range sizes {
		var b bytes.Buffer
		if err := png.Encode(&b, renderSize(s)); err != nil {
			panic(err)
		}
		pngs = append(pngs, b.Bytes())
	}

	ico := encodeICO(sizes, pngs)
	if err := os.WriteFile(out, ico, 0o644); err != nil {
		panic(err)
	}
	println("wrote", out, len(ico), "bytes")
}

// encodeICO wraps PNG images in an .ico container (PNG-compressed entries, which
// every modern browser supports).
func encodeICO(sizes []int, pngs [][]byte) []byte {
	var buf bytes.Buffer
	le := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }

	le(uint16(0))           // reserved
	le(uint16(1))           // type: icon
	le(uint16(len(sizes)))  // image count

	offset := 6 + 16*len(sizes)
	for i, s := range sizes {
		dim := byte(s) // 0 would mean 256; our sizes are < 256
		buf.WriteByte(dim)                       // width
		buf.WriteByte(dim)                       // height
		buf.WriteByte(0)                         // palette
		buf.WriteByte(0)                         // reserved
		le(uint16(1))                            // color planes
		le(uint16(32))                           // bits per pixel
		le(uint32(len(pngs[i])))                 // image byte size
		le(uint32(offset))                       // offset to image
		offset += len(pngs[i])
	}
	for _, p := range pngs {
		buf.Write(p)
	}
	return buf.Bytes()
}
