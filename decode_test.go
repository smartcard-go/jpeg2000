package jpeg2000_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/smartcard-go/jpeg2000"
)

const eightBitStep = 0x101 // one step of an 8-bit sample, in 16-bit units

func TestDecodeCorpus(t *testing.T) {
	tests := []struct {
		file      string
		covers    string
		tolerance uint32
	}{
		{file: "rgb_lossless.jp2", covers: "5/3 wavelet, reversible colour transform, JP2 container"},
		{file: "rgb_lossy.jp2", covers: "9/7 wavelet, irreversible colour transform", tolerance: eightBitStep},
		{file: "gray_lossless.jp2", covers: "a single component"},
		{file: "gray_lossy.j2k", covers: "9/7 on a bare codestream", tolerance: eightBitStep},
		{file: "gray16_lossless.jp2", covers: "16-bit samples"},
		{file: "rgba_lossless.jp2", covers: "opacity, named by a channel definition box"},
		{file: "rgb_tiled.j2k", covers: "a tile grid"},
		{file: "rgb_layers.jp2", covers: "four quality layers"},
		{file: "rgb_precincts.j2k", covers: "precincts smaller than the resolution"},
		{file: "rgb_rlcp.j2k", covers: "RLCP progression"},
		{file: "rgb_rpcl.j2k", covers: "RPCL progression"},
		{file: "rgb_cprl.j2k", covers: "CPRL progression"},
		{file: "rgb_no_levels.jp2", covers: "no wavelet decomposition at all"},
		{file: "rgb_no_mct.jp2", covers: "components coded independently"},
		{file: "rgb_tiny.jp2", covers: "an image smaller than one code-block"},
		{file: "rgb_everything.j2k", covers: "tiles, precincts and layers together"},
		{file: "cinema_tall.j2k", covers: "the 2K cinema coding parameters: CPRL over precincts down the picture", tolerance: eightBitStep},
		{file: "cinema_wide.j2k", covers: "the 2K cinema coding parameters: CPRL over precincts across the picture", tolerance: eightBitStep},
		{file: "subsampled_rpcl.j2k", covers: "RPCL over components sampled differently"},
		{file: "subsampled_pcrl.j2k", covers: "PCRL over components sampled differently"},
		{file: "subsampled_cprl.j2k", covers: "CPRL over components sampled differently"},
		{file: "subsampled_rpcl_offset.j2k", covers: "RPCL from an offset origin, in tiles that start before it"},
		{file: "subsampled_pcrl_offset.j2k", covers: "PCRL from an offset origin, in tiles that start before it"},
		{file: "subsampled_cprl_offset.j2k", covers: "CPRL from an offset origin, in tiles that start before it"},
		{file: "vsc.j2k", covers: "the vertically causal context"},
		{file: "vsc_reset_segment.j2k", covers: "vertically causal, reset, predictable termination and segmentation symbols"},
		{file: "bypass.j2k", covers: "the arithmetic-coder bypass, its segments running from layer to layer"},
		{file: "termall.j2k", covers: "termination on every coding pass"},
		{file: "all_styles.j2k", covers: "all six code-block styles at once"},
		{file: "roi.j2k", covers: "a region of interest as OpenJPEG marks one, nothing in it scaled"},
		{file: "poc.j2k", covers: "progression order changes in a tile-part header, over part of the picture each"},
		{file: "poc_repeated.j2k", covers: "a progression order change whose packets have all been sent"},
		{file: "sycc420.jp2", covers: "sYCC, named by the JP2 header, its chroma at 4:2:0"},
		{file: "sycc444.jp2", covers: "sYCC, named by the JP2 header, nothing subsampled"},
		{file: "ycc420.j2k", covers: "a bare codestream at 4:2:0, taken for sYCC as OpenJPEG takes it"},
		{file: "ycc422.j2k", covers: "a bare codestream at 4:2:2, taken for sYCC as OpenJPEG takes it"},
	}

	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			t.Logf("covers %s", tt.covers)
			got, format := decodeFile(t, filepath.Join("testdata", tt.file))
			if want := filepath.Ext(tt.file)[1:]; format != want {
				t.Errorf("image.Decode reported format %q, want %q", format, want)
			}
			want, _ := decodeFile(t, filepath.Join("testdata", stem(tt.file)+".png"))
			compare(t, got, want, tt.tolerance)
		})
	}
}

func TestDecodeConfigMatchesDecode(t *testing.T) {
	for _, file := range corpusFiles(t) {
		t.Run(filepath.Base(file), func(t *testing.T) {
			raw := readFile(t, file)
			cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("DecodeConfig: %v", err)
			}
			img, gotFormat := decodeFile(t, file)
			if format != gotFormat {
				t.Errorf("format = %q, want %q", format, gotFormat)
			}
			if b := img.Bounds(); cfg.Width != b.Dx() || cfg.Height != b.Dy() {
				t.Errorf("config says %dx%d, decode gave %v", cfg.Width, cfg.Height, b)
			}
			if cfg.ColorModel != img.ColorModel() {
				t.Errorf("config colour model %T, decode gave %T", cfg.ColorModel, img.ColorModel())
			}
		})
	}
}

// OpenJPEG writes the progression order changes of poc.j2k into its first
// tile-part's header, and each progression's packets into a tile-part of its
// own. The same changes read the same from the main header, and from each
// tile-part's header in turn, every one continuing the tile's progression.
func TestProgressionOrderChangesInEitherHeader(t *testing.T) {
	main, parts := takeApart(t, readFile(t, "testdata/poc.j2k"))
	i := slices.IndexFunc(parts[0].segments, func(seg []byte) bool { return binary.BigEndian.Uint16(seg) == 0xFF5F })
	if i < 0 || len(parts) != 3 {
		t.Fatalf("poc.j2k has %d tile-parts, and its POC at %d of the first one's header", len(parts), i)
	}
	poc := parts[0].segments[i]
	parts[0].segments = slices.Delete(parts[0].segments, i, i+1)

	split := slices.Clone(parts)
	for k := range split {
		// Each progression is seven bytes, after the marker and its length.
		entry := poc[4+7*k : 4+7*(k+1)]
		split[k].segments = append(slices.Clip(split[k].segments), slices.Concat([]byte{0xFF, 0x5F, 0, 9}, entry))
	}
	want, _ := decodeFile(t, "testdata/poc.png")
	for _, tt := range []struct {
		name string
		data []byte
	}{
		{"main header", putTogether(append(main, poc), parts)},
		{"every tile-part header", putTogether(main, split)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := jpeg2000.Decode(bytes.NewReader(tt.data))
			if err != nil {
				t.Fatal(err)
			}
			compare(t, got, want, 0)
		})
	}
}

// tilePart is a tile-part taken apart: its SOT marker segment, the marker
// segments of its header, and its data.
type tilePart struct {
	sot      []byte
	segments [][]byte
	data     []byte
}

// takeApart splits a codestream into its main header's marker segments and its
// tile-parts.
func takeApart(t *testing.T, cs []byte) (main [][]byte, parts []tilePart) {
	t.Helper()
	segment := func(pos int) []byte {
		return cs[pos : pos+2+int(binary.BigEndian.Uint16(cs[pos+2:]))]
	}
	pos := 2
	for binary.BigEndian.Uint16(cs[pos:]) != 0xFF90 {
		main = append(main, segment(pos))
		pos += len(main[len(main)-1])
	}
	for binary.BigEndian.Uint16(cs[pos:]) == 0xFF90 {
		end := pos + int(binary.BigEndian.Uint32(cs[pos+6:]))
		tp := tilePart{sot: cs[pos : pos+12]}
		for pos += 12; binary.BigEndian.Uint16(cs[pos:]) != 0xFF93; pos += len(tp.segments[len(tp.segments)-1]) {
			tp.segments = append(tp.segments, segment(pos))
		}
		tp.data = cs[pos+2 : end]
		parts = append(parts, tp)
		pos = end
	}
	return main, parts
}

// putTogether is the inverse of takeApart, each tile-part's length made good.
func putTogether(main [][]byte, parts []tilePart) []byte {
	out := slices.Concat(append([][]byte{{0xFF, 0x4F}}, main...)...)
	for _, tp := range parts {
		header := slices.Concat(tp.segments...)
		sot := bytes.Clone(tp.sot)
		binary.BigEndian.PutUint32(sot[6:], uint32(len(sot)+len(header)+2+len(tp.data)))
		out = slices.Concat(out, sot, header, []byte{0xFF, 0x93}, tp.data)
	}
	return append(out, 0xFF, 0xD9)
}

func TestUnsupportedColourspace(t *testing.T) {
	raw := readFile(t, "testdata/cmyk.jp2")
	if _, err := jpeg2000.Decode(bytes.NewReader(raw)); !errors.Is(err, jpeg2000.ErrUnsupported) {
		t.Errorf("Decode: %v, want ErrUnsupported", err)
	}
	if _, err := jpeg2000.DecodeConfig(bytes.NewReader(raw)); !errors.Is(err, jpeg2000.ErrUnsupported) {
		t.Errorf("DecodeConfig: %v, want ErrUnsupported", err)
	}
}

func TestDecodeRejectsMalformed(t *testing.T) {
	full := readFile(t, "testdata/rgb_lossless.jp2")
	tests := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"signature box only", full[:12]},
		{"truncated header", full[:40]},
		{"no codestream", append(bytes.Clone(full[:12]), make([]byte, 64)...)},
		{"codestream without SOC", append([]byte{0xFF, 0x4F, 0xFF, 0x51}, 0, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if img, err := jpeg2000.Decode(bytes.NewReader(tt.data)); err == nil {
				t.Fatalf("decoded %v from malformed input", img.Bounds())
			}
		})
	}

	t.Run("truncated codestream", func(t *testing.T) {
		// Every cut through the headers, and three dozen through the tile data: a
		// cut there decodes most of a picture, which takes its time under -race.
		want := image.Rect(0, 0, 61, 47)
		data := bytes.Index(full, []byte{0xFF, 0x93}) + 2
		cuts := make([]int, 0, data+36)
		for n := range data {
			cuts = append(cuts, n)
		}
		for n := data; n < len(full); n += (len(full) - data) / 36 {
			cuts = append(cuts, n)
		}
		for _, n := range cuts {
			img, err := jpeg2000.Decode(bytes.NewReader(full[:n]))
			if err != nil {
				continue
			}
			if img.Bounds() != want {
				t.Fatalf("truncation to %d bytes gave bounds %v, want %v", n, img.Bounds(), want)
			}
		}
	})
}

// The facial image of the NIST reference PIV card, as the card stores it.
func TestDecodeNISTFacialImage(t *testing.T) {
	const wantDigest = "7ac9b275c11cb7c0f398f3073c079d9d82f081b3c853dfc0216ba066f5241b92"

	raw, err := os.ReadFile("testdata/nist_facial.jp2")
	if err != nil {
		t.Fatal(err)
	}
	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if format != "jp2" {
		t.Errorf("format = %q", format)
	}
	if want := image.Rect(0, 0, 480, 640); img.Bounds() != want {
		t.Fatalf("bounds = %v, want %v", img.Bounds(), want)
	}
	rgba, ok := img.(*image.RGBA)
	if !ok {
		t.Fatalf("decoded to %T, want *image.RGBA", img)
	}
	if got := hex.EncodeToString(sha256Sum(rgba.Pix)); got != wantDigest {
		t.Errorf("pixel digest = %s, want %s", got, wantDigest)
	}
}

func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

func corpusFiles(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, pattern := range []string{"testdata/*.jp2", "testdata/*.j2k"} {
		files, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if filepath.Base(file) != "cmyk.jp2" {
				out = append(out, file)
			}
		}
	}
	return out
}

func readFile(tb testing.TB, name string) []byte {
	tb.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		tb.Fatal(err)
	}
	return raw
}

func decodeFile(t *testing.T, name string) (image.Image, string) {
	t.Helper()
	img, format, err := image.Decode(bytes.NewReader(readFile(t, name)))
	if err != nil {
		t.Fatalf("decoding %s: %v", name, err)
	}
	return img, format
}

func stem(name string) string {
	return name[:len(name)-len(filepath.Ext(name))]
}

func compare(t *testing.T, got, want image.Image, tolerance uint32) {
	t.Helper()
	if got.Bounds() != want.Bounds() {
		t.Fatalf("bounds = %v, want %v", got.Bounds(), want.Bounds())
	}
	var worst uint32
	var worstAt string
	differing := 0
	b := got.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			g := color.NRGBA64Model.Convert(got.At(x, y)).(color.NRGBA64)
			w := color.NRGBA64Model.Convert(want.At(x, y)).(color.NRGBA64)
			d := max(diff(g.R, w.R), diff(g.G, w.G), diff(g.B, w.B), diff(g.A, w.A))
			if d == 0 {
				continue
			}
			differing++
			if d > worst {
				worst, worstAt = d, fmt.Sprintf("(%d,%d): %v, want %v", x, y, g, w)
			}
		}
	}
	if worst > tolerance {
		t.Errorf("%d samples differ, worst by %d (tolerance %d) at %s", differing, worst, tolerance, worstAt)
	}
}

func diff(a, b uint16) uint32 {
	if a > b {
		return uint32(a - b)
	}
	return uint32(b - a)
}

// FuzzDecode starts from the corpus files, each cut to a couple of kilobytes:
// a larger seed is slower to decode and to mutate into anything new, and a cut
// one still carries the headers and the first packets, which is where the
// code-block styles, regions of interest and progression order changes tell.
// A mutant that describes a large picture is held to a few megabytes, for the
// same reason.
func FuzzDecode(f *testing.F) {
	for _, pattern := range []string{"testdata/*.jp2", "testdata/*.j2k"} {
		files, err := filepath.Glob(pattern)
		if err != nil {
			f.Fatal(err)
		}
		for _, file := range files {
			raw := readFile(f, file)
			f.Add(raw[:min(len(raw), 2<<10)])
		}
	}
	opts := &jpeg2000.DecodeOptions{MaxMemory: 8 << 20}
	f.Fuzz(func(t *testing.T, data []byte) {
		img, err := jpeg2000.DecodeWithOptions(bytes.NewReader(data), opts)
		switch {
		case err != nil && img != nil:
			t.Fatalf("returned both a %v picture and %v", img.Bounds(), err)
		case err == nil && img == nil:
			t.Fatal("returned neither a picture nor an error")
		}
	})
}
