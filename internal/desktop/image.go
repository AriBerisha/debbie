package desktop

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
)

// What a screenshot is sent as. A model sees no more than about 1,500
// pixels of the long edge (Claude scales bigger images down, and counts
// about one token for 750 pixels), so a 4K screen goes as about 1,460×820:
// zooming in shows the details.
const (
	maxEdge   = 1568
	maxPixels = 1_200_000
	maxPNG    = 3_000_000 // a screenshot heavier as a PNG goes as a JPEG
)

// fit scales a screenshot down to what is sent.
func fit(img *image.RGBA) *image.RGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	scale := math.Min(1, math.Min(float64(maxEdge)/float64(max(w, h)), math.Sqrt(maxPixels/float64(w*h))))
	if scale >= 1 {
		return img
	}
	return scaleDown(img, max(1, int(math.Round(float64(w)*scale))), max(1, int(math.Round(float64(h)*scale))))
}

// scaleDown averages an image down to dw×dh pixels.
func scaleDown(src *image.RGBA, dw, dh int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	out := image.NewRGBA(image.Rect(0, 0, dw, dh))
	col := make([]int, sw) // the column of the output each column of the source adds to
	for x := range sw {
		col[x] = x * dw / sw
	}
	sums := make([]uint32, dw*4)
	for dy := range dh {
		y0, y1 := dy*sh/dh, max(dy*sh/dh+1, (dy+1)*sh/dh)
		clear(sums)
		for y := y0; y < y1; y++ {
			row := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
			for x := range sw {
				s := sums[col[x]*4:]
				p := row[x*4:]
				s[0] += uint32(p[0])
				s[1] += uint32(p[1])
				s[2] += uint32(p[2])
				s[3]++
			}
		}
		o := out.Pix[dy*out.Stride:]
		for dx := range dw {
			s := sums[dx*4:]
			if n := s[3]; n > 0 {
				o[dx*4], o[dx*4+1], o[dx*4+2] = uint8(s[0]/n), uint8(s[1]/n), uint8(s[2]/n)
			}
			o[dx*4+3] = 0xff
		}
	}
	return out
}

// encode makes a screenshot a PNG, which keeps text sharp, or a JPEG when
// a PNG would weigh too much, as for photos.
func encode(img *image.RGBA) ([]byte, string, error) {
	var b bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&b, img); err != nil {
		return nil, "", fmt.Errorf("encoding the screenshot: %w", err)
	}
	if b.Len() <= maxPNG {
		return b.Bytes(), "image/png", nil
	}
	b.Reset()
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 85}); err != nil {
		return nil, "", fmt.Errorf("encoding the screenshot: %w", err)
	}
	return b.Bytes(), "image/jpeg", nil
}

// opaque sets every pixel's alpha, which screen captures leave as
// whatever the screen's unused byte held.
func opaque(img *image.RGBA) {
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 0xff
	}
}
