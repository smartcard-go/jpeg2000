package jpeg2000_test

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"testing"

	"github.com/smartcard-go/jpeg2000"
)

func ExampleEncode() {
	src := image.NewGray(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			src.SetGray(x, y, color.Gray{Y: uint8((x + y) * 8)})
		}
	}

	var buf bytes.Buffer
	if err := jpeg2000.Encode(&buf, src, &jpeg2000.Options{Quality: 100}); err != nil {
		panic(err)
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(buf.Bytes()))
	if err != nil {
		panic(err)
	}
	dst, err := jpeg2000.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		panic(err)
	}
	fmt.Printf("format=%s size=%dx%d decoded=%dx%d\n", format, cfg.Width, cfg.Height, dst.Bounds().Dx(), dst.Bounds().Dy())
	// Output:
	// format=jp2 size=16x16 decoded=16x16
}

func BenchmarkEncodeDecode64(b *testing.B) {
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 4), G: uint8(y * 4), B: 128, A: 255})
		}
	}

	var encoded bytes.Buffer
	if err := jpeg2000.Encode(&encoded, img, &jpeg2000.Options{Quality: 80}); err != nil {
		b.Fatal(err)
	}
	raw := encoded.Bytes()

	b.Run("Encode", func(b *testing.B) {
		var buf bytes.Buffer
		for b.Loop() {
			buf.Reset()
			if err := jpeg2000.Encode(&buf, img, &jpeg2000.Options{Quality: 80}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Decode", func(b *testing.B) {
		for b.Loop() {
			if _, err := jpeg2000.Decode(bytes.NewReader(raw)); err != nil {
				b.Fatal(err)
			}
		}
	})
}
