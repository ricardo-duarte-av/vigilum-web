package matrix

import (
	"image"
	"image/color"
	"strings"
	"testing"
)

func decode83(s string) int {
	v := 0
	for _, c := range s {
		v = v*83 + strings.IndexRune(base83, c)
	}
	return v
}

func TestBlurhash(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 300, 200))
	for y := range 200 {
		for x := range 300 {
			img.Set(x, y, color.RGBA{200, 40, 90, 255})
		}
	}
	h := blurhash(img)
	// Size flag, max AC, DC (4), 11 AC components (2 each).
	if len(h) != 1+1+4+11*2 {
		t.Fatalf("length %d: %q", len(h), h)
	}
	if got := decode83(h[:1]); got != 3+2*9 {
		t.Errorf("components flag %d", got)
	}
	dc := decode83(h[2:6])
	if r, g, b := dc>>16, dc>>8&255, dc&255; r != 200 || g != 40 || b != 90 {
		t.Errorf("average colour %d,%d,%d", r, g, b)
	}
	// Gradients, checked against the reference encoder (npm blurhash 2).
	for _, c := range []struct {
		w, h int
		want string
	}{{64, 40, "LGHLG52*|WKGqJR#jqaeh6fgfSfl"}, {30, 64, "T77:%;3H#{l:aZjpdCeTfUp}bXjy"}} {
		g := image.NewRGBA(image.Rect(0, 0, c.w, c.h))
		for y := range c.h {
			for x := range c.w {
				g.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 6), uint8((x * y) % 256), 255})
			}
		}
		if got := blurhash(g); got != c.want {
			t.Errorf("%dx%d: %q, want %q", c.w, c.h, got, c.want)
		}
	}
	tall := image.NewRGBA(image.Rect(0, 0, 100, 300))
	if got := decode83(blurhash(tall)[:1]); got != 2+3*9 {
		t.Errorf("portrait flag %d", got)
	}
}
