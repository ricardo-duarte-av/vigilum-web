package sample

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
)

// The sample's images, generated (no files to ship). Each has its own
// palette and a grid, so scaling and cropping are easy to see.
var imageSpecs = map[string]struct {
	w, h   int
	c1, c2 color.RGBA
}{
	"hero":   {1600, 900, color.RGBA{0x1e, 0x88, 0xe5, 0xff}, color.RGBA{0x8e, 0x24, 0xaa, 0xff}},
	"wide":   {2400, 600, color.RGBA{0xff, 0x8f, 0x00, 0xff}, color.RGBA{0xd8, 0x1b, 0x60, 0xff}},
	"tall":   {600, 1200, color.RGBA{0x00, 0x89, 0x7b, 0xff}, color.RGBA{0x1a, 0x23, 0x7e, 0xff}},
	"square": {800, 800, color.RGBA{0x43, 0xa0, 0x47, 0xff}, color.RGBA{0xf9, 0xa8, 0x25, 0xff}},
	"small":  {320, 200, color.RGBA{0x6d, 0x4c, 0x41, 0xff}, color.RGBA{0xff, 0xcc, 0x80, 0xff}},
	"poster": {1280, 720, color.RGBA{0x26, 0x32, 0x38, 0xff}, color.RGBA{0xe5, 0x39, 0x35, 0xff}},
	"icon":   {64, 64, color.RGBA{0x5e, 0x35, 0xb1, 0xff}, color.RGBA{0x00, 0xac, 0xc1, 0xff}},
	"pixel":  {1, 1, color.RGBA{0, 0, 0, 0}, color.RGBA{0, 0, 0, 0}},
}

func renderImage(name string) ([]byte, bool) {
	spec, ok := imageSpecs[name]
	if !ok {
		return nil, false
	}
	img := image.NewRGBA(image.Rect(0, 0, spec.w, spec.h))
	grid := max(spec.w, spec.h) / 8
	for y := range spec.h {
		for x := range spec.w {
			t := (float64(x)/float64(max(spec.w, 1)) + float64(y)/float64(max(spec.h, 1))) / 2
			c := mix(spec.c1, spec.c2, t)
			if grid > 4 && (x%grid < 2 || y%grid < 2) {
				c = mix(c, color.RGBA{0xff, 0xff, 0xff, 0xff}, 0.35)
			}
			// A circle in the middle, to see distortion.
			dx, dy := float64(x-spec.w/2), float64(y-spec.h/2)
			if r := float64(min(spec.w, spec.h)) / 4; grid > 4 && math.Abs(math.Hypot(dx, dy)-r) < 3 {
				c = color.RGBA{0xff, 0xff, 0xff, 0xff}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img)
	return buf.Bytes(), true
}

func mix(a, b color.RGBA, t float64) color.RGBA {
	l := func(x, y uint8) uint8 { return uint8(float64(x)*(1-t) + float64(y)*t) }
	return color.RGBA{l(a.R, b.R), l(a.G, b.G), l(a.B, b.B), l(a.A, b.A)}
}

// renderTone is a short WAV (a 440 Hz tone), the podcast enclosure.
func renderTone() []byte {
	const rate, secs = 16000, 2
	n := rate * secs
	var buf bytes.Buffer
	w := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	buf.WriteString("RIFF")
	w(uint32(36 + n*2))
	buf.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1)) // PCM
	w(uint16(1)) // mono
	w(uint32(rate))
	w(uint32(rate * 2))
	w(uint16(2))
	w(uint16(16))
	buf.WriteString("data")
	w(uint32(n * 2))
	for i := range n {
		fade := math.Min(1, float64(n-i)/2000)
		w(int16(math.Sin(2*math.Pi*440*float64(i)/rate) * 8000 * fade))
	}
	return buf.Bytes()
}
