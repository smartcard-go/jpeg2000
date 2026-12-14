package jpeg2000_test

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/smartcard-go/jpeg2000"
)

func TestEncodeRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		img  image.Image
		opts *jpeg2000.Options
	}{
		{name: "colour", img: picture(61, 47)},
		{name: "greyscale", img: grey(picture(61, 47))},
		{name: "opacity", img: transparent(picture(61, 47))},
		{name: "16-bit greyscale", img: deepGrey(61, 47)},
		{name: "16-bit colour", img: deepColour(61, 47)},
		{name: "16-bit extremes", img: extremes(61, 47)},
		{name: "16-bit greyscale extremes", img: grey16(extremes(61, 47))},
		{name: "premultiplied source", img: rgba(transparent(picture(61, 47)))},
		{name: "16-bit premultiplied source", img: rgba64(transparent(picture(61, 47)))},
		{name: "one pixel", img: picture(1, 1)},
		{name: "one row", img: picture(64, 1)},
		{name: "one column", img: picture(1, 64)},
		{name: "odd bounds", img: picture(37, 23)},
		{name: "exactly one code-block", img: picture(64, 64)},
		{name: "several code-blocks", img: picture(200, 150)},
		{name: "flat", img: flat(40, 40, color.RGBA{R: 9, G: 200, B: 3, A: 255})},

		{name: "one level", img: picture(61, 47), opts: &jpeg2000.Options{Levels: 1}},
		{name: "two levels", img: picture(61, 47), opts: &jpeg2000.Options{Levels: 2}},
		{name: "more levels than the image has", img: picture(9, 5), opts: &jpeg2000.Options{Levels: 12}},
		{name: "ten levels", img: picture(200, 150), opts: &jpeg2000.Options{Levels: 10}},
		{name: "thirty-two levels", img: picture(37, 29), opts: &jpeg2000.Options{Levels: 32}},
		{name: "small code-blocks", img: picture(200, 150), opts: &jpeg2000.Options{CodeblockWidth: 4, CodeblockHeight: 4}},
		{name: "wide code-blocks", img: picture(200, 150), opts: &jpeg2000.Options{CodeblockWidth: 1024, CodeblockHeight: 4}},
		{name: "bare codestream", img: picture(61, 47), opts: &jpeg2000.Options{Codestream: true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := jpeg2000.Encode(&buf, tt.img, tt.opts); err != nil {
				t.Fatalf("Encode: %v", err)
			}
			wantFormat := "jp2"
			if tt.opts != nil && tt.opts.Codestream {
				wantFormat = "j2k"
			}
			got, format, err := image.Decode(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("decoding %d bytes back: %v", buf.Len(), err)
			}
			if format != wantFormat {
				t.Errorf("format = %q, want %q", format, wantFormat)
			}
			compare(t, got, shifted(tt.img), 0)
		})
	}
}

// A premultiplied picture is written premultiplied, with the JP2 header saying
// so, and read back the same: un-premultiplying it at eight bits would lose
// what the colour of a translucent pixel had below its opacity.
func TestEncodePremultipliedOpacity(t *testing.T) {
	for _, src := range []image.Image{rgba(transparent(picture(61, 47))), rgba64(transparent(picture(61, 47)))} {
		t.Run(fmt.Sprintf("%T", src), func(t *testing.T) {
			var buf bytes.Buffer
			if err := jpeg2000.Encode(&buf, src, nil); err != nil {
				t.Fatal(err)
			}
			got, err := jpeg2000.Decode(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			if got.ColorModel() != src.ColorModel() {
				t.Fatalf("decoded to %T, want %T", got, src)
			}
			b := src.Bounds()
			for y := b.Min.Y; y < b.Max.Y; y++ {
				for x := b.Min.X; x < b.Max.X; x++ {
					if g, w := color.RGBA64Model.Convert(got.At(x, y)), color.RGBA64Model.Convert(src.At(x, y)); g != w {
						t.Fatalf("(%d,%d) = %v, want %v", x, y, g, w)
					}
				}
			}
		})
	}
}

func TestEncodeReencodesTheCorpus(t *testing.T) {
	for _, file := range corpusFiles(t) {
		t.Run(filepath.Base(file), func(t *testing.T) {
			src, _ := decodeFile(t, file)
			var buf bytes.Buffer
			if err := jpeg2000.Encode(&buf, src, nil); err != nil {
				t.Fatalf("Encode: %v", err)
			}
			got, err := jpeg2000.Decode(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			compare(t, got, src, 0)
		})
	}
}

func TestEncodeConfig(t *testing.T) {
	tests := []struct {
		name  string
		img   image.Image
		model color.Model
	}{
		{"colour", picture(9, 5), color.RGBAModel},
		{"greyscale", grey(picture(9, 5)), color.GrayModel},
		{"opacity", transparent(picture(9, 5)), color.NRGBAModel},
		{"premultiplied opacity", rgba(transparent(picture(9, 5))), color.RGBAModel},
		{"16-bit premultiplied opacity", rgba64(transparent(picture(9, 5))), color.RGBA64Model},
		{"16-bit", deepGrey(9, 5), color.Gray16Model},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := jpeg2000.Encode(&buf, tt.img, nil); err != nil {
				t.Fatal(err)
			}
			cfg, format, err := image.DecodeConfig(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("DecodeConfig: %v", err)
			}
			if format != "jp2" {
				t.Errorf("format = %q", format)
			}
			if b := tt.img.Bounds(); cfg.Width != b.Dx() || cfg.Height != b.Dy() {
				t.Errorf("config says %dx%d, want %v", cfg.Width, cfg.Height, b)
			}
			if cfg.ColorModel != tt.model {
				t.Errorf("colour model %T, want %T", cfg.ColorModel, tt.model)
			}
		})
	}
}

func TestEncodeRejectsBadOptions(t *testing.T) {
	tests := []struct {
		name string
		img  image.Image
		opts *jpeg2000.Options
	}{
		{"no image", nil, nil},
		{"empty image", image.NewRGBA(image.Rect(0, 0, 0, 4)), nil},
		{"negative levels", picture(8, 8), &jpeg2000.Options{Levels: -1}},
		{"too many levels", picture(8, 8), &jpeg2000.Options{Levels: 40}},
		{"code-block not a power of two", picture(8, 8), &jpeg2000.Options{CodeblockWidth: 24}},
		{"code-block too small", picture(8, 8), &jpeg2000.Options{CodeblockWidth: 2}},
		{"code-block too big", picture(8, 8), &jpeg2000.Options{CodeblockWidth: 2048}},
		{"code-block area too large", picture(8, 8), &jpeg2000.Options{CodeblockWidth: 1024, CodeblockHeight: 8}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := jpeg2000.Encode(&bytes.Buffer{}, tt.img, tt.opts); err == nil {
				t.Fatal("encoded without complaint")
			}
		})
	}
}

func TestEncodeRefusesHugeImages(t *testing.T) {
	err := jpeg2000.Encode(&bytes.Buffer{}, &vast{image.Rect(0, 0, 1<<14, 1<<14)}, nil)
	if !errors.Is(err, jpeg2000.ErrUnsupported) {
		t.Errorf("Encode: %v, want ErrUnsupported", err)
	}
}

type vast struct{ rect image.Rectangle }

func (*vast) ColorModel() color.Model   { return color.RGBAModel }
func (v *vast) Bounds() image.Rectangle { return v.rect }
func (*vast) At(int, int) color.Color   { return color.RGBA{A: 255} }

func picture(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{
				R: uint8(x * 255 / max(w-1, 1)),
				G: uint8(y * 255 / max(h-1, 1)),
				B: uint8((uint32(x)*2654435761 + uint32(y)*40503) >> 5),
				A: 255,
			}
			if x > w/4 && x < w/2 && y > h/4 && y < h/2 {
				c = color.RGBA{R: 255, G: 255, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func flat(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: c}, image.Point{}, draw.Src)
	return img
}

func grey(src image.Image) *image.Gray {
	b := src.Bounds()
	img := image.NewGray(b)
	draw.Draw(img, b, src, b.Min, draw.Src)
	return img
}

func transparent(src image.Image) *image.NRGBA {
	b := src.Bounds()
	img := image.NewNRGBA(b)
	draw.Draw(img, b, src, b.Min, draw.Src)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := img.NRGBAAt(x, y)
			c.A = uint8((x*7 + y*11) % 256)
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func rgba(src image.Image) *image.RGBA {
	b := src.Bounds()
	img := image.NewRGBA(b)
	draw.Draw(img, b, src, b.Min, draw.Src)
	return img
}

func rgba64(src image.Image) *image.RGBA64 {
	b := src.Bounds()
	img := image.NewRGBA64(b)
	draw.Draw(img, b, src, b.Min, draw.Src)
	return img
}

func deepGrey(w, h int) *image.Gray16 {
	img := image.NewGray16(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetGray16(x, y, color.Gray16{Y: uint16((x*1013 + y*517) % 65536)})
		}
	}
	return img
}

func deepColour(w, h int) *image.RGBA64 {
	img := image.NewRGBA64(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA64(x, y, color.RGBA64{
				R: uint16((x*1013 + y*7) % 65536),
				G: uint16((y*997 + x*3) % 65536),
				B: uint16((x*y*13 + 1) % 65536),
				A: 0xFFFF,
			})
		}
	}
	return img
}

// extremes swings every channel between 0 and full scale, in a different
// pattern each, for the largest coefficients sixteen bits can make: the
// decoder holds the reversible transform's integers in float32, exact only
// below 2^24.
func extremes(w, h int) *image.RGBA64 {
	img := image.NewRGBA64(image.Rect(0, 0, w, h))
	full := func(on bool) uint16 {
		if on {
			return 0xFFFF
		}
		return 0
	}
	for y := range h {
		for x := range w {
			img.SetRGBA64(x, y, color.RGBA64{
				R: full((x+y)%2 == 0),
				G: full(x%2 == 1),
				B: full((x/3+y/2)%2 == 0),
				A: 0xFFFF,
			})
		}
	}
	return img
}

func grey16(src image.Image) *image.Gray16 {
	b := src.Bounds()
	img := image.NewGray16(b)
	draw.Draw(img, b, src, b.Min, draw.Src)
	return img
}

func shifted(src image.Image) image.Image {
	b := src.Bounds()
	if b.Min == (image.Point{}) {
		return src
	}
	return &translated{src, b.Min}
}

type translated struct {
	image.Image

	by image.Point
}

func (t *translated) Bounds() image.Rectangle {
	return t.Image.Bounds().Sub(t.by)
}

func (t *translated) At(x, y int) color.Color {
	return t.Image.At(x+t.by.X, y+t.by.Y)
}

func TestEncodeToDisk(t *testing.T) {
	dir := os.Getenv("J2K_OUT")
	if dir == "" {
		t.Skip("set J2K_OUT to a directory to write the encoder's output to")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	cases := map[string]image.Image{
		"colour":    picture(61, 47),
		"greyscale": grey(picture(61, 47)),
		"opacity":   transparent(picture(61, 47)),
		"deep":      deepGrey(61, 47),
		"large":     picture(300, 200),
		"odd":       picture(37, 23),
	}
	for _, file := range corpusFiles(t) {
		src, _ := decodeFile(t, file)
		cases["corpus_"+stem(filepath.Base(file))] = src
	}

	written := 0
	for name, img := range cases {
		var ref bytes.Buffer
		if err := png.Encode(&ref, img); err != nil {
			t.Fatalf("%s: PNG: %v", name, err)
		}
		write(t, filepath.Join(dir, name+".png"), ref.Bytes())

		for _, opts := range []*jpeg2000.Options{nil, {Quality: 90}, {Quality: 50}, {Quality: 10}} {
			suffix := ""
			if opts != nil {
				suffix = fmt.Sprintf(".q%02d", opts.Quality)
			}
			var buf bytes.Buffer
			if err := jpeg2000.Encode(&buf, img, opts); err != nil {
				t.Fatalf("%s%s: Encode: %v", name, suffix, err)
			}
			write(t, filepath.Join(dir, name+suffix+".jp2"), buf.Bytes())
			written++
		}
	}
	t.Logf("wrote %d files for %d pictures to %s", written, len(cases), dir)
}

func write(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func FuzzEncodeRoundTrip(f *testing.F) {
	f.Add(uint8(61), uint8(47), uint8(5), uint8(6), uint8(6), uint8(0), []byte{1, 2, 3, 4, 5})
	f.Add(uint8(1), uint8(1), uint8(0), uint8(2), uint8(2), uint8(50), []byte{9})
	f.Add(uint8(70), uint8(3), uint8(9), uint8(10), uint8(2), uint8(100), []byte{0, 255, 128})

	f.Fuzz(func(t *testing.T, w, h, levels, xcb, ycb, quality uint8, pix []byte) {
		if len(pix) == 0 {
			return
		}
		img := image.NewNRGBA(image.Rect(0, 0, int(w%80)+1, int(h%80)+1))
		for i := range img.Pix {
			img.Pix[i] = pix[i%len(pix)]
		}
		opts := &jpeg2000.Options{
			Levels:          int(levels % 12),
			CodeblockWidth:  1 << (xcb % 12),
			CodeblockHeight: 1 << (ycb % 12),
			Quality:         int(quality % 101),
		}

		var buf bytes.Buffer
		if err := jpeg2000.Encode(&buf, img, opts); err != nil {
			return // an option out of range is a refusal, not a failure
		}
		got, err := jpeg2000.Decode(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("%dx%d levels=%d code-block %dx%d: encoded %d bytes that will not decode: %v",
				img.Bounds().Dx(), img.Bounds().Dy(), opts.Levels,
				opts.CodeblockWidth, opts.CodeblockHeight, buf.Len(), err)
		}
		if got.Bounds() != img.Bounds() {
			t.Fatalf("bounds = %v, want %v", got.Bounds(), img.Bounds())
		}
		if opts.Quality != 0 {
			return // lossy: decodable and the right shape is all that is owed
		}
		for y := range img.Bounds().Dy() {
			for x := range img.Bounds().Dx() {
				g := color.NRGBA64Model.Convert(got.At(x, y)).(color.NRGBA64)
				w := color.NRGBA64Model.Convert(img.At(x, y)).(color.NRGBA64)
				if g != w {
					t.Fatalf("%dx%d levels=%d code-block %dx%d: (%d,%d) = %v, want %v",
						img.Bounds().Dx(), img.Bounds().Dy(), opts.Levels,
						opts.CodeblockWidth, opts.CodeblockHeight, x, y, g, w)
				}
			}
		}
	})
}

func TestEncodeQuality(t *testing.T) {
	src := picture(200, 150)

	type result struct {
		size int
		psnr float64
	}
	got := map[int]result{}
	for _, q := range []int{100, 90, 75, 50, 25, 10, 1} {
		var buf bytes.Buffer
		if err := jpeg2000.Encode(&buf, src, &jpeg2000.Options{Quality: q}); err != nil {
			t.Fatalf("quality %d: %v", q, err)
		}
		back, err := jpeg2000.Decode(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("quality %d: decoding %d bytes: %v", q, buf.Len(), err)
		}
		if back.Bounds() != src.Bounds() {
			t.Fatalf("quality %d: bounds %v, want %v", q, back.Bounds(), src.Bounds())
		}
		got[q] = result{buf.Len(), psnr(t, src, back)}
		t.Logf("quality %3d: %6d bytes, %.1f dB", q, got[q].size, got[q].psnr)
	}

	for _, pair := range [][2]int{{100, 90}, {90, 75}, {75, 50}, {50, 25}, {25, 10}, {10, 1}} {
		hi, lo := got[pair[0]], got[pair[1]]
		if lo.size >= hi.size {
			t.Errorf("quality %d is %d bytes, not smaller than quality %d at %d",
				pair[1], lo.size, pair[0], hi.size)
		}
		if lo.psnr >= hi.psnr {
			t.Errorf("quality %d is %.1f dB, not worse than quality %d at %.1f",
				pair[1], lo.psnr, pair[0], hi.psnr)
		}
	}
	if got[100].psnr < 45 {
		t.Errorf("quality 100 is only %.1f dB", got[100].psnr)
	}
	if got[1].psnr > 40 {
		t.Errorf("quality 1 is %.1f dB, which is not a low quality at all", got[1].psnr)
	}

	var lossless bytes.Buffer
	if err := jpeg2000.Encode(&lossless, src, nil); err != nil {
		t.Fatal(err)
	}
	if got[50].size >= lossless.Len() {
		t.Errorf("quality 50 is %d bytes against %d lossless", got[50].size, lossless.Len())
	}
}

func TestEncodeRejectsQualityOutOfRange(t *testing.T) {
	for _, q := range []int{-1, 101, 1000} {
		if err := jpeg2000.Encode(&bytes.Buffer{}, picture(8, 8), &jpeg2000.Options{Quality: q}); err == nil {
			t.Errorf("quality %d was accepted", q)
		}
	}
}

func TestEncodeQualityAcrossImages(t *testing.T) {
	tests := []struct {
		name string
		img  image.Image
	}{
		{"colour", picture(61, 47)},
		{"greyscale", grey(picture(61, 47))},
		{"opacity", transparent(picture(61, 47))},
		{"16-bit", deepGrey(61, 47)},
		{"one pixel", picture(1, 1)},
		{"flat", flat(40, 40, color.RGBA{R: 9, G: 200, B: 3, A: 255})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := jpeg2000.Encode(&buf, tt.img, &jpeg2000.Options{Quality: 60}); err != nil {
				t.Fatalf("Encode: %v", err)
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("DecodeConfig: %v", err)
			}
			back, err := jpeg2000.Decode(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if b := back.Bounds(); cfg.Width != b.Dx() || cfg.Height != b.Dy() {
				t.Errorf("config says %dx%d, decode gave %v", cfg.Width, cfg.Height, b)
			}
			if back.Bounds() != tt.img.Bounds() {
				t.Fatalf("bounds = %v, want %v", back.Bounds(), tt.img.Bounds())
			}
		})
	}
}

func psnr(t *testing.T, want, got image.Image) float64 {
	t.Helper()
	var sum float64
	var n int
	b := want.Bounds()
	for y := range b.Dy() {
		for x := range b.Dx() {
			r1, g1, b1, _ := want.At(b.Min.X+x, b.Min.Y+y).RGBA()
			r2, g2, b2, _ := got.At(x, y).RGBA()
			for _, pair := range [][2]uint32{{r1, r2}, {g1, g2}, {b1, b2}} {
				d := (float64(pair[0]) - float64(pair[1])) / 0x101
				sum += d * d
				n++
			}
		}
	}
	if sum == 0 {
		return math.Inf(1)
	}
	return 20 * math.Log10(255/math.Sqrt(sum/float64(n)))
}

// The quantization steps come from synthesis norms, and measuring one took a
// signal twice as long for every decomposition level: 18 levels allocated ten
// gigabytes, and the 32 that Options allows would have asked for terabytes.
func TestEncodeLossyAtManyLevels(t *testing.T) {
	src := picture(37, 29)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := jpeg2000.Encode(&bytes.Buffer{}, src, &jpeg2000.Options{Levels: 18, Quality: 50}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 128<<20 {
		t.Fatalf("18 levels allocated %d bytes", n)
	}

	var buf bytes.Buffer
	if err := jpeg2000.Encode(&buf, src, &jpeg2000.Options{Levels: 32, Quality: 50}); err != nil {
		t.Fatal(err)
	}
	back, err := jpeg2000.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if got := psnr(t, src, back); got < 30 {
		t.Errorf("32 levels at quality 50: %.1f dB", got)
	}
}
