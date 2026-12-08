package jpeg2000

import (
	"bytes"
	"image"
	"image/color"
	"testing"
)

// A component subsampled by two from an odd origin starts at ceil(x0/2), so the
// image's first column and row lie before its first sample and take that one.
// Every coefficient is zero, which makes every sample the mid-grey of the level
// shift.
func TestSubsampledComponentsFromAnOddOrigin(t *testing.T) {
	cs := aCodestream(9, 9)
	cs.x0, cs.y0 = 1, 1
	cs.comps = []component{{depth: 8, dx: 1, dy: 1}, {depth: 8, dx: 2, dy: 2}, {depth: 8, dx: 2, dy: 2}}
	img, err := Decode(bytes.NewReader(writeCodestream(cs, []byte{0})))
	if err != nil {
		t.Fatal(err)
	}
	want := color.RGBA{R: 0x80, G: 0x80, B: 0x80, A: 0xFF}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if got := img.(*image.RGBA).RGBAAt(x, y); got != want {
				t.Fatalf("(%d,%d) = %v, want %v", x, y, got, want)
			}
		}
	}
}
