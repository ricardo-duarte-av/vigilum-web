package matrix

import (
	"image"
	"math"

	"golang.org/x/image/draw"
)

// blurhashSide is the size images are scaled down to before hashing; the
// hash keeps only a few colour components, so more pixels add nothing.
const blurhashSide = 64

// blurhash encodes img as a BlurHash (https://blurha.sh) with 4×3
// components, or 3×4 for portrait images.
func blurhash(img image.Image) string {
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return ""
	}
	cx, cy := 4, 3
	if b.Dy() > b.Dx() {
		cx, cy = 3, 4
	}
	w, h := b.Dx(), b.Dy()
	if s := float64(blurhashSide) / float64(max(w, h)); s < 1 {
		w, h = max(1, int(float64(w)*s)), max(1, int(float64(h)*s))
	}
	small := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.ApproxBiLinear.Scale(small, small.Bounds(), img, b, draw.Src, nil)

	lin := make([][3]float64, w*h)
	for y := range h {
		for x := range w {
			o := small.PixOffset(x, y)
			lin[y*w+x] = [3]float64{srgbToLinear(small.Pix[o]), srgbToLinear(small.Pix[o+1]), srgbToLinear(small.Pix[o+2])}
		}
	}
	factors := make([][3]float64, 0, cx*cy)
	for j := range cy {
		for i := range cx {
			norm := 2.0
			if i == 0 && j == 0 {
				norm = 1
			}
			var f [3]float64
			for y := range h {
				by := math.Cos(math.Pi * float64(j) * float64(y) / float64(h))
				for x := range w {
					basis := by * math.Cos(math.Pi*float64(i)*float64(x)/float64(w))
					p := lin[y*w+x]
					f[0] += basis * p[0]
					f[1] += basis * p[1]
					f[2] += basis * p[2]
				}
			}
			scale := norm / float64(w*h)
			factors = append(factors, [3]float64{f[0] * scale, f[1] * scale, f[2] * scale})
		}
	}

	out := encode83(nil, (cx-1)+(cy-1)*9, 1)
	maxAC := 1.0
	if len(factors) > 1 {
		// As the reference encoder does: the largest value, not magnitude.
		actual := math.Inf(-1)
		for _, f := range factors[1:] {
			actual = max(actual, f[0], f[1], f[2])
		}
		q := int(math.Max(0, math.Min(82, math.Floor(actual*166-0.5))))
		maxAC = float64(q+1) / 166
		out = encode83(out, q, 1)
	} else {
		out = encode83(out, 0, 1)
	}
	dc := factors[0]
	out = encode83(out, linearToSRGB(dc[0])<<16|linearToSRGB(dc[1])<<8|linearToSRGB(dc[2]), 4)
	for _, f := range factors[1:] {
		qv := func(v float64) int {
			return int(math.Max(0, math.Min(18, math.Floor(signPow(v/maxAC, 0.5)*9+9.5))))
		}
		out = encode83(out, qv(f[0])*19*19+qv(f[1])*19+qv(f[2]), 2)
	}
	return string(out)
}

const base83 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz#$%*+,-.:;=?@[]^_{|}~"

func encode83(out []byte, v, length int) []byte {
	for i := 1; i <= length; i++ {
		d := v / int(math.Pow(83, float64(length-i))) % 83
		out = append(out, base83[d])
	}
	return out
}

func srgbToLinear(c uint8) float64 {
	v := float64(c) / 255
	if v <= 0.04045 {
		return v / 12.92
	}
	return math.Pow((v+0.055)/1.055, 2.4)
}

func linearToSRGB(v float64) int {
	v = math.Max(0, math.Min(1, v))
	if v <= 0.0031308 {
		return int(v*12.92*255 + 0.5)
	}
	return int((1.055*math.Pow(v, 1/2.4)-0.055)*255 + 0.5)
}

func signPow(v, exp float64) float64 {
	return math.Copysign(math.Pow(math.Abs(v), exp), v)
}
