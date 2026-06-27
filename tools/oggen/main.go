// Command oggen renders the OpenGraph share image (web/og.png).
//
// It is a build-time tool, kept in its own module so the main service never
// depends on golang.org/x/image. Run it from anywhere after changing the design:
//
//	cd tools/oggen && go run .
//
// It reads the dotted-world land mask straight out of web/index.html (single
// source of truth) and writes web/og.png. Requires the DejaVu fonts
// (fonts-dejavu-core on Debian).
package main

import (
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const W, H = 1200, 630

// palette (mirrors web/index.html)
var (
	bg    = [3]float64{12, 27, 33}    // #0c1b21
	aqua   = [3]float64{70, 214, 197}  // #46d6c5
	amber  = [3]float64{244, 179, 74}  // #f4b34a
	signal = [3]float64{82, 224, 160}  // #52e0a0 (server pin + arc)
	ink   = [3]float64{8, 23, 27}     // #08171b (sheep strokes)
	dotC  = [3]float64{120, 152, 158} // map dots
	textC = color.RGBA{232, 241, 241, 255}
	muteC = color.RGBA{136, 161, 165, 255}
)

var img *image.RGBA

func clamp(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func blend(x, y int, c [3]float64, a float64) {
	if x < 0 || y < 0 || x >= W || y >= H || a <= 0 {
		return
	}
	if a > 1 {
		a = 1
	}
	o := img.RGBAAt(x, y)
	img.SetRGBA(x, y, color.RGBA{
		clamp(float64(o.R)*(1-a) + c[0]*a),
		clamp(float64(o.G)*(1-a) + c[1]*a),
		clamp(float64(o.B)*(1-a) + c[2]*a),
		255,
	})
}

func disc(cx, cy, r float64, c [3]float64, a float64) {
	for y := int(cy - r); y <= int(cy+r); y++ {
		for x := int(cx - r); x <= int(cx+r); x++ {
			d := math.Hypot(float64(x)+0.5-cx, float64(y)+0.5-cy)
			if d <= r {
				edge := 1.0
				if d > r-1 {
					edge = r - d
				}
				blend(x, y, c, a*edge)
			}
		}
	}
}

type pt struct{ x, y float64 }

// --- minimal SVG path reader: enough for the sheep mark (M m L l H h V v A a Z) ---

func tokenize(d string) (cmds []byte, nums []float64) {
	i, n := 0, len(d)
	for i < n {
		c := d[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			cmds = append(cmds, c)
			nums = append(nums, math.NaN()) // marker: a command sits here
			i++
			continue
		}
		if c == ' ' || c == ',' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		j := i
		if d[j] == '+' || d[j] == '-' {
			j++
		}
		for j < n && d[j] >= '0' && d[j] <= '9' {
			j++
		}
		if j < n && d[j] == '.' {
			j++
			for j < n && d[j] >= '0' && d[j] <= '9' {
				j++
			}
		}
		f, _ := strconv.ParseFloat(d[i:j], 64)
		cmds = append(cmds, 0)
		nums = append(nums, f)
		i = j
	}
	return
}

func arcPoints(x1, y1, rx, ry float64, laf, sf bool, x2, y2 float64) []pt {
	if rx == 0 || ry == 0 {
		return []pt{{x2, y2}}
	}
	rx, ry = math.Abs(rx), math.Abs(ry)
	dx, dy := (x1-x2)/2, (y1-y2)/2
	if lam := dx*dx/(rx*rx) + dy*dy/(ry*ry); lam > 1 {
		s := math.Sqrt(lam)
		rx, ry = rx*s, ry*s
	}
	num := rx*rx*ry*ry - rx*rx*dy*dy - ry*ry*dx*dx
	den := rx*rx*dy*dy + ry*ry*dx*dx
	co := 0.0
	if den != 0 {
		co = math.Sqrt(math.Max(0, num/den))
	}
	if laf == sf {
		co = -co
	}
	cxp, cyp := co*rx*dy/ry, -co*ry*dx/rx
	cx := cxp + (x1+x2)/2
	cy := cyp + (y1+y2)/2
	ang := func(ux, uy, vx, vy float64) float64 {
		a := math.Acos(math.Max(-1, math.Min(1, (ux*vx+uy*vy)/(math.Hypot(ux, uy)*math.Hypot(vx, vy)))))
		if ux*vy-uy*vx < 0 {
			return -a
		}
		return a
	}
	t1 := ang(1, 0, (dx-cxp)/rx, (dy-cyp)/ry)
	dt := ang((dx-cxp)/rx, (dy-cyp)/ry, (-dx-cxp)/rx, (-dy-cyp)/ry)
	if !sf && dt > 0 {
		dt -= 2 * math.Pi
	}
	if sf && dt < 0 {
		dt += 2 * math.Pi
	}
	steps := int(math.Max(10, math.Abs(dt)/(math.Pi/36)))
	out := make([]pt, 0, steps)
	for i := 1; i <= steps; i++ {
		t := t1 + dt*float64(i)/float64(steps)
		out = append(out, pt{rx*math.Cos(t) + cx, ry*math.Sin(t) + cy})
	}
	return out
}

// flatten returns each subpath as a polyline in the path's own coordinate space.
func flatten(d string) [][]pt {
	cmds, nums := tokenize(d)
	var subs [][]pt
	var cur []pt
	var cx, cy, sx, sy float64
	k := 0
	num := func() float64 { v := nums[k]; k++; return v }
	var cmd byte
	for k < len(cmds) {
		if cmds[k] != 0 {
			cmd = cmds[k]
			k++
		}
		switch cmd {
		case 'M':
			if len(cur) > 0 {
				subs = append(subs, cur)
			}
			cx, cy = num(), num()
			sx, sy = cx, cy
			cur = []pt{{cx, cy}}
			cmd = 'L'
		case 'm':
			if len(cur) > 0 {
				subs = append(subs, cur)
			}
			cx, cy = cx+num(), cy+num()
			sx, sy = cx, cy
			cur = []pt{{cx, cy}}
			cmd = 'l'
		case 'L':
			cx, cy = num(), num()
			cur = append(cur, pt{cx, cy})
		case 'l':
			cx, cy = cx+num(), cy+num()
			cur = append(cur, pt{cx, cy})
		case 'H':
			cx = num()
			cur = append(cur, pt{cx, cy})
		case 'h':
			cx += num()
			cur = append(cur, pt{cx, cy})
		case 'V':
			cy = num()
			cur = append(cur, pt{cx, cy})
		case 'v':
			cy += num()
			cur = append(cur, pt{cx, cy})
		case 'A', 'a':
			rx, ry := num(), num()
			num() // x-axis rotation (always 0 for the mark)
			laf, sf := num() != 0, num() != 0
			var ex, ey float64
			if cmd == 'A' {
				ex, ey = num(), num()
			} else {
				ex, ey = cx+num(), cy+num()
			}
			cur = append(cur, arcPoints(cx, cy, rx, ry, laf, sf, ex, ey)...)
			cx, cy = ex, ey
		case 'Z', 'z':
			cur = append(cur, pt{sx, sy})
			subs = append(subs, cur)
			cur = nil
			cx, cy = sx, sy
		default:
			k++ // unknown; skip a value to avoid a stall
		}
	}
	if len(cur) > 0 {
		subs = append(subs, cur)
	}
	return subs
}

// strokePolyline stamps round-capped strokes (radius r) along a px-space polyline.
func strokePolyline(p []pt, r float64, c [3]float64) {
	for i := 1; i < len(p); i++ {
		a, b := p[i-1], p[i]
		seg := math.Hypot(b.x-a.x, b.y-a.y)
		steps := int(seg) + 1
		for s := 0; s <= steps; s++ {
			t := float64(s) / float64(steps)
			disc(a.x+(b.x-a.x)*t, a.y+(b.y-a.y)*t, r, c, 1)
		}
	}
}

// gradient rounded square (aqua→amber), then the sheep strokes on top.
func drawMark(mx, my, size float64) {
	rad := size * 0.28
	hw, hh := size/2, size/2
	ccx, ccy := mx+hw, my+hh
	for y := int(my); y < int(my+size); y++ {
		for x := int(mx); x < int(mx+size); x++ {
			qx := math.Abs(float64(x)+0.5-ccx) - (hw - rad)
			qy := math.Abs(float64(y)+0.5-ccy) - (hh - rad)
			sd := math.Min(math.Max(qx, qy), 0) + math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) - rad
			a := math.Max(0, math.Min(1, 0.5-sd))
			if a <= 0 {
				continue
			}
			t := ((float64(x) - mx) + (float64(y) - my)) / (2 * size)
			col := [3]float64{aqua[0] + (amber[0]-aqua[0])*t, aqua[1] + (amber[1]-aqua[1])*t, aqua[2] + (amber[2]-aqua[2])*t}
			blend(x, y, col, a)
		}
	}
	const pad = 20.0
	scale := (size - 2*pad) / 24
	stroke := 1.7 * scale / 2
	toPx := func(p []pt) []pt {
		out := make([]pt, len(p))
		for i, q := range p {
			out[i] = pt{mx + pad + q.x*scale, my + pad + q.y*scale}
		}
		return out
	}
	sheep := []string{
		"M7.2 8.2A4 4 0 0 1 14 5.8a3.4 3.4 0 0 1 4.2 4.4 3.8 3.8 0 0 1-1.7 7.2H8.2a4.6 4.6 0 0 1-1-9.2Z",
		"M8 17.5v1.8m8-1.8v1.8M5.4 9.8 3.8 8.6M18.2 10l2-1.2",
	}
	for _, d := range sheep {
		for _, sp := range flatten(d) {
			strokePolyline(toPx(sp), stroke, ink)
		}
	}
}

func face(path string, size float64) font.Face {
	b, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	f, err := opentype.Parse(b)
	if err != nil {
		panic(err)
	}
	fc, err := opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		panic(err)
	}
	return fc
}

func textWidth(fc font.Face, s string) int {
	return (&font.Drawer{Face: fc}).MeasureString(s).Round()
}

func drawText(fc font.Face, s string, col color.Color, x, baseline int) {
	d := &font.Drawer{Dst: img, Src: image.NewUniform(col), Face: fc, Dot: fixed.P(x, baseline)}
	d.DrawString(s)
}

type mask struct {
	W, H                   int
	LonL, LonR, LatT, LatB float64
	Mask                   string
}

func main() {
	_, self, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(self), "..", "..")

	// "hero" mode draws just the map + pins + arc (no brand lockup), centred
	// vertically, for use as a page hero banner. Default mode is the branded
	// OpenGraph share image.
	hero := len(os.Args) > 1 && os.Args[1] == "hero"

	src, err := os.ReadFile(filepath.Join(root, "web", "index.html"))
	if err != nil {
		panic(err)
	}
	mm := regexp.MustCompile(`const MAP=(\{.*?\});`).FindSubmatch(src)
	if mm == nil {
		panic("MAP not found in web/index.html")
	}
	var m mask
	if err := json.Unmarshal(mm[1], &m); err != nil {
		panic(err)
	}
	bits, _ := base64.StdEncoding.DecodeString(m.Mask)
	bit := func(x, y int) bool { i := y*m.W + x; return (bits[i>>3]>>(7-uint(i&7)))&1 == 1 }

	img = image.NewRGBA(image.Rect(0, 0, W, H))

	// background: petrol + two soft radial accent glows
	type glow struct {
		cx, cy, r, s float64
		col          [3]float64
	}
	for y := 0; y < H; y++ {
		for x := 0; x < W; x++ {
			r, g, b := bg[0], bg[1], bg[2]
			for _, gl := range []glow{{150, -50, 780, 0.17, aqua}, {1110, 10, 720, 0.14, amber}} {
				if t := 1 - math.Hypot(float64(x)-gl.cx, float64(y)-gl.cy)/gl.r; t > 0 {
					in := t * t * gl.s
					r += gl.col[0] * in
					g += gl.col[1] * in
					b += gl.col[2] * in
				}
			}
			img.SetRGBA(x, y, color.RGBA{clamp(r), clamp(g), clamp(b), 255})
		}
	}

	// dotted world map
	mw := 860.0
	mh := mw * (m.LatT - m.LatB) / (m.LonR - m.LonL)
	x0, y0 := (W-mw)/2, 70.0
	if hero {
		y0 = (H - mh) / 2 // centre the map vertically; no brand lockup below
	}
	cw := mw / float64(m.W)
	for cy := 0; cy < m.H; cy++ {
		for cx := 0; cx < m.W; cx++ {
			if bit(cx, cy) {
				disc(x0+(float64(cx)+0.5)*cw, y0+(float64(cy)+0.5)*mh/float64(m.H), cw*0.36, dotC, 0.62)
			}
		}
	}
	// "you" ↔ server with a dotted arc between them, mirroring the live map:
	// an amber "you" pin, a hollow green server pin, and a dotted connecting
	// arc. London → Tampa makes a nice transatlantic sweep.
	proj := func(lon, lat float64) (float64, float64) {
		return x0 + (lon-m.LonL)/(m.LonR-m.LonL)*mw, y0 + (m.LatT-lat)/(m.LatT-m.LatB)*mh
	}
	ux, uy := proj(-0.13, 51.51)  // you: London
	sx, sy := proj(-82.49, 28.01) // server: Tampa, Florida

	// dotted arc: a quadratic bezier lifted above the chord (same shape and
	// lift as the live canvas), stamped as evenly spaced dots.
	off := math.Min(math.Hypot(sx-ux, sy-uy)*0.16, mh*0.28)
	bx, by := (ux+sx)/2, (uy+sy)/2-off
	const arcN = 240
	for i := 0; i <= arcN; i += 6 {
		t := float64(i) / arcN
		mt := 1 - t
		px := mt*mt*ux + 2*mt*t*bx + t*t*sx
		py := mt*mt*uy + 2*mt*t*by + t*t*sy
		disc(px, py, 2, signal, 0.6)
	}

	// server pin: hollow green ring (like the live `.pin.srv`)
	disc(sx, sy, 13, signal, 0.16) // soft glow
	ring := make([]pt, 0, 49)
	for i := 0; i <= 48; i++ {
		a := float64(i) / 48 * 2 * math.Pi
		ring = append(ring, pt{sx + 6*math.Cos(a), sy + 6*math.Sin(a)})
	}
	strokePolyline(ring, 1.6, signal)

	// you pin: solid amber (like the live `.pin`)
	disc(ux, uy, 19, amber, 0.16) // soft glow
	disc(ux, uy, 8, amber, 1)

	// brand lockup: [mark] IP Mutton, centred, with tagline beneath
	// (omitted in hero mode — the page overlays its own title there)
	if !hero {
		bold := face("/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf", 76)
		reg := face("/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf", 30)
		const markSize, gap, wordBaseline = 96.0, 20, 522
		word := "IP Mutton"
		wt := textWidth(bold, word)
		groupW := int(markSize) + gap + wt
		gx := (W - groupW) / 2
		drawMark(float64(gx), wordBaseline-27-markSize/2, markSize)
		drawText(bold, word, textC, gx+int(markSize)+gap, wordBaseline)
		tag := "The address the internet sees"
		drawText(reg, tag, muteC, (W-textWidth(reg, tag))/2, 582)
	}

	outName := "og.png"
	if hero {
		outName = "hero.png"
	}
	out := filepath.Join(root, "web", outName)
	f, err := os.Create(out)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		panic(err)
	}
	println("wrote", out)
}
