package jpeg2000

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"image"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// aCodestream is the least the parser accepts: one 8-bit component, no wavelet
// decomposition and a single tile covering the picture.
func aCodestream(w, h int) *codestream {
	return &codestream{
		x1: w, y1: h, txs: w, tys: h,
		comps: []component{{depth: 8, dx: 1, dy: 1}},
		cod:   codingStyle{layers: 1, xcb: 6, ycb: 6, reversible: true},
		qcd:   quantization{guard: 2, exponents: []int{8}},
	}
}

// writeCodestream emits the main header, one tile-part per data slice, and EOC.
func writeCodestream(cs *codestream, tileParts ...[]byte) []byte {
	m := &markers{}
	cs.writeMainHeader(m)
	for i, data := range tileParts {
		m.writeTilePart(i, data)
	}
	m.u16(mEOC)
	return m.out
}

func TestABoxLengthCannotWrapPastTheBoundsCheck(t *testing.T) {
	for _, length := range []uint32{0x7FFFFFFF, 0xFFFFFFFF, 0x80000000} {
		data := make([]byte, 1000)
		binary.BigEndian.PutUint32(data[0:], 100)
		binary.BigEndian.PutUint32(data[4:], 0x6A502020) // jP, unhandled here
		binary.BigEndian.PutUint32(data[100:], length)
		binary.BigEndian.PutUint32(data[104:], boxContiguous)

		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("length %#x panicked: %v", length, p)
				}
			}()
			if c := parseContainer(data); len(c.codestream) > len(data) {
				t.Errorf("length %#x yielded %d bytes from a %d-byte buffer",
					length, len(c.codestream), len(data))
			}
		}()
	}
}

func TestNestedHeaderBoxesDoNotExhaustTheStack(t *testing.T) {
	const hdr = 8
	const depth = 12_000_000

	buf := make([]byte, depth*hdr)
	for i := range depth {
		off := i * hdr
		binary.BigEndian.PutUint32(buf[off:], uint32((depth-i)*hdr))
		binary.BigEndian.PutUint32(buf[off+4:], boxHeader)
	}
	if c := parseContainer(buf); len(c.codestream) > len(buf) {
		t.Errorf("codestream is %d bytes from a %d-byte buffer", len(c.codestream), len(buf))
	}
}

func TestSubsamplingCannotHideTheSizeOfThePicture(t *testing.T) {
	// The one component divides down to 1024 by 1024 samples, well inside the
	// budget, while the picture spans the undivided grid: 68 gigapixels.
	const side = 255 * 1024
	cs := aCodestream(side, side)
	cs.comps[0].dx, cs.comps[0].dy = 255, 255

	_, err := decodeBytes(writeCodestream(cs, []byte{0}), nil)
	if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "261120 by 261120 picture") {
		t.Fatalf("decode: %v, want the picture refused", err)
	}
}

func TestATilePartCannotNameATileOutsideTheGrid(t *testing.T) {
	cs := aCodestream(64, 64) // one tile, so index 0 is the only one there is
	if _, err := decodeBytes(writeCodestream(cs, nil), nil); err != nil {
		t.Fatalf("the tile that exists: %v", err)
	}

	m := &markers{}
	cs.writeMainHeader(m)
	for idx := 1; idx <= 64; idx++ {
		m.writeTilePart(idx, nil)
	}
	m.u16(mEOC)

	// A tile-part allocates a table per component as it is parsed, so the index has
	// to be refused there rather than once the whole header has been read.
	_, err := parseCodestream(m.out)
	if err == nil || !strings.Contains(err.Error(), "outside the 1 by 1 grid") {
		t.Fatalf("parseCodestream: %v, want a refusal naming the grid", err)
	}
}

// The length of a code-block's contribution is up to 39 bits wide, which is
// negative in a 32-bit int and slices backwards: run with GOARCH=386 to see it
// bite.
func TestAContributionLengthCannotGoNegative(t *testing.T) {
	w := &bitWriter{}
	w.bit(1) // a non-empty packet
	w.bit(1) // whose one code-block is included
	w.bit(1) // with no leading zero bit-planes
	w.bit(0) // and one coding pass
	for range 29 {
		w.bit(1) // grow Lblock from 3 to its ceiling of 32
	}
	w.bit(0)
	for range 32 {
		w.bit(1) // a contribution of 0xFFFFFFFF bytes
	}
	w.align()

	// No such bytes are there, so the packet reads as truncated and the picture is
	// blank; the point is that it neither panics nor reads backwards.
	if _, err := decodeBytes(writeCodestream(aCodestream(1, 1), w.out), nil); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

func TestPacketsCannotOutrunTheTileDataTheyDescribe(t *testing.T) {
	// 4 by 4 code-blocks put 4096 of them in the one precinct, and every byte of
	// tile data is a packet that walks all of them: one bit says the packet is not
	// empty, the next puts the whole inclusion tree past the threshold.
	cs := aCodestream(256, 256)
	cs.cod.layers, cs.cod.xcb, cs.cod.ycb = 65535, 2, 2

	data := writeCodestream(cs, bytes.Repeat([]byte{0x80}, 8192))
	_, err := decodeBytes(data, nil)
	if err == nil || !strings.Contains(err.Error(), "more code-blocks") {
		t.Fatalf("decode: %v, want a refusal naming the code-block budget", err)
	}
}

// Under termination on every pass, a packet header ends a codeword segment
// every three bits, and the decoder keeps where each one ends: a word for every
// three bits of the file, unless the memory limit is charged for them.
func TestCodewordSegmentsAreCharged(t *testing.T) {
	cs := aCodestream(1, 1)
	cs.cod.cbStyle, cs.cod.layers = styleTerminal, 1024
	w := &bitWriter{}
	for layer := range cs.cod.layers {
		w.bit(1) // a non-empty packet
		w.bit(1) // whose one code-block is included
		if layer == 0 {
			w.bit(1) // with no leading zero bit-planes
		}
		w.write(0xFFFF, 16) // 164 coding passes
		w.bit(0)            // Lblock stays at 3
		w.write(0, 164*3)   // each pass a segment of no bytes
		w.align()
	}
	data := writeCodestream(cs, w.out)

	_, err := DecodeWithOptions(bytes.NewReader(data), &DecodeOptions{MaxMemory: 512 << 10})
	if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "codeword segments") {
		t.Errorf("under 512 KiB: %v, want the segments refused", err)
	}
	if _, err := Decode(bytes.NewReader(data)); err != nil {
		t.Errorf("under the default limit: %v", err)
	}
}

// Each progression order change walks every packet within its bounds, those
// already read among them, so a tile's are held to 32: unbounded, every
// fourteen-byte tile-part could add 9,362 more walks of 65,535 layers.
func TestProgressionOrderChangesAreBounded(t *testing.T) {
	cs := aCodestream(1, 1)
	cs.cod.layers = 65535
	everything := []byte{0, 0, 0xFF, 0xFF, 1, 1, progLRCP}
	for _, total := range []int{maxProgressionChanges, maxProgressionChanges + 1} {
		m := &markers{}
		cs.writeMainHeader(m)
		for i, n := range []int{total / 2, total - total/2} {
			poc := bytes.Repeat(everything, n)
			sot := &markers{}
			sot.u16(0)
			sot.u32(12 + 4 + len(poc) + 2 + 1)
			sot.u8(i)
			sot.u8(2)
			m.segment(mSOT, sot.out)
			m.segment(mPOC, poc)
			m.u16(mSOD)
			m.u8(0) // an empty packet
		}
		m.u16(mEOC)

		_, err := decodeBytes(m.out, nil)
		switch {
		case total <= maxProgressionChanges && err != nil:
			t.Errorf("%d progression order changes: %v", total, err)
		case total > maxProgressionChanges && !errors.Is(err, ErrUnsupported):
			t.Errorf("%d progression order changes: %v, want them refused", total, err)
		}
	}
}

// B.3 puts the image origin inside the first tile. Without the whole of it a
// one-pixel picture can sit at the far corner of a grid with a million tiles,
// and every tile-part index in that grid is in range — so each 14-byte
// tile-part still buys two tables of one pointer per component.
func TestTheImageMustStartInsideTheFirstTile(t *testing.T) {
	cs := aCodestream(1, 1)
	cs.x0, cs.y0 = 1<<20, 0
	cs.x1, cs.y1 = cs.x0+1, 1
	cs.txs, cs.tys = 1, 1

	if _, err := decodeBytes(writeCodestream(cs, []byte{0}), nil); err == nil {
		t.Error("a one-pixel image on a 2^20-tile grid was accepted")
	} else {
		t.Logf("refused: %v", err)
	}

	// The ordinary case — origin inside the first tile — still decodes.
	ok := aCodestream(8, 8)
	if _, err := decodeBytes(writeCodestream(ok, []byte{0}), nil); err != nil && !strings.Contains(err.Error(), "tile data") {
		t.Errorf("an ordinary codestream was refused: %v", err)
	}
}

// secondSIZ is a codestream with one component in its SIZ, a tile-part, then a
// second SIZ with three and a tile-part whose QCC names component 2: the tile's
// tables were sized for one.
const secondSIZ = "ff4fff510029000000000008000000080000000000000000000000080000000800000000000000000001070101" +
	"ff52000c00000001000004040001ff5c00044040ff90000a00000000000f0001ff9300" +
	"ff51002f000000000008000000080000000000000000000000080000000800000000000000000003070101070101070101" +
	"ff90000a0000000000160102ff5d0005024040ff9300ffd9"

func TestSIZComesFirstAndOnly(t *testing.T) {
	again, err := hex.DecodeString(secondSIZ)
	if err != nil {
		t.Fatal(err)
	}
	ok := writeCodestream(aCodestream(8, 8), []byte{0})
	sizEnd := 4 + int(binary.BigEndian.Uint16(ok[4:]))
	codEnd := sizEnd + 2 + int(binary.BigEndian.Uint16(ok[sizEnd+2:]))
	tileParts := bytes.Index(ok, []byte{0xFF, 0x90})

	// DecodeConfig reads no further than the first tile-part, so it is held only to
	// what comes before.
	tests := []struct {
		name       string
		data       []byte
		mainHeader bool
	}{
		{"a second SIZ after a tile-part", again, false},
		{"COD before SIZ", slices.Concat(ok[:2], ok[sizEnd:codEnd], ok[2:sizEnd], ok[codEnd:]), true},
		{"COD after a tile-part", slices.Concat(ok[:len(ok)-2], ok[sizEnd:codEnd], ok[len(ok)-2:]), false},
		{"QCD between tile-parts", slices.Concat(ok[:tileParts], ok[tileParts:len(ok)-2], ok[codEnd:tileParts], ok[tileParts:]), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseCodestream(tt.data); err == nil {
				t.Error("parseCodestream accepted it")
			}
			if _, err := Decode(bytes.NewReader(tt.data)); err == nil {
				t.Error("Decode accepted it")
			}
			if _, _, err := image.DecodeConfig(bytes.NewReader(tt.data)); err == nil && tt.mainHeader {
				t.Error("image.DecodeConfig accepted it")
			}
		})
	}
	if _, err := Decode(bytes.NewReader(ok)); err != nil {
		t.Errorf("the codestream they were cut from: %v", err)
	}
}

// allocated reports what f allocates, in bytes.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// An 82-byte header can describe an 8192 by 8192 picture, which takes several
// hundred megabytes to decode even with no coded data in it.
func TestAPictureIsChargedBeforeItIsAllocated(t *testing.T) {
	cs := aCodestream(8192, 8192)
	cs.cod.levels = 5
	data := writeCodestream(cs, []byte{0})

	var err error
	if n := allocated(func() { _, err = Decode(bytes.NewReader(data)) }); n > 1<<20 {
		t.Errorf("refusing it allocated %d bytes", n)
	}
	if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "MaxMemory") {
		t.Errorf("Decode: %v, want the memory limit named", err)
	}

	small := writeCodestream(aCodestream(512, 512), []byte{0})
	if _, err := DecodeWithOptions(bytes.NewReader(small), &DecodeOptions{MaxMemory: 1 << 20}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("1 MiB for a 512 by 512 picture: %v, want it refused", err)
	}
	if _, err := DecodeWithOptions(bytes.NewReader(small), &DecodeOptions{MaxMemory: 2 << 20}); err != nil {
		t.Errorf("2 MiB for a 512 by 512 picture: %v", err)
	}
	if _, err := DecodeWithOptions(bytes.NewReader(small), &DecodeOptions{MaxMemory: -1}); err == nil {
		t.Error("a negative limit was taken")
	}
}

// Coefficients take memory only where a code-block carries data: a picture
// without any costs its component plane and the picture returned, five bytes
// a pixel, and no transform at all.
func TestCodeblocksWithoutDataCostNothing(t *testing.T) {
	cs := aCodestream(2048, 2048)
	cs.cod.levels = 5
	data := writeCodestream(cs, []byte{0})

	var img image.Image
	var err error
	n := allocated(func() { img, err = Decode(bytes.NewReader(data)) })
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(2048 * 2048 * 5); n > want+want/4 {
		t.Errorf("decoding allocated %d bytes, want about %d", n, want)
	}
	if got := img.(*image.Gray).GrayAt(1000, 1000).Y; got != 0x80 {
		t.Errorf("sample = %#x, want the mid-grey of the level shift", got)
	}
}

// manyComponents is a codestream of n components, 32 decomposition levels and
// the given layer count over tiles one sample wide, each tile-part carrying a
// byte of data. With dx = 2 the tiles at odd positions hold no sample of any
// component.
func manyComponents(n, dx, layers, tiles int) []byte {
	cs := &codestream{
		x1: dx * tiles, y1: 1, txs: 1, tys: 1,
		cod: codingStyle{layers: layers, levels: 32, xcb: 4, ycb: 4, reversible: true},
		qcd: quantization{guard: 2, exponents: []int{8}},
	}
	for range n {
		cs.comps = append(cs.comps, component{depth: 8, dx: dx, dy: 1})
	}
	m := &markers{}
	cs.writeMainHeader(m)
	for i := range tiles {
		m.writeTilePart(dx*i+dx-1, []byte{0})
	}
	m.u16(mEOC)
	return m.out
}

// finishes runs f, failing the test if it takes longer than d.
func finishes(t *testing.T, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("still running after %v", d)
	}
}

// A 3 KB header names 1,000 components, 65,535 layers and 32 levels for a tile
// that holds no sample of any of them, so there is not one packet to read.
func TestATileWithoutSamplesCostsNothing(t *testing.T) {
	data := manyComponents(1000, 2, 65535, 1)
	var n uint64
	finishes(t, 5*time.Second, func() {
		n = allocated(func() {
			if _, err := Decode(bytes.NewReader(data)); err != nil {
				t.Errorf("Decode: %v", err)
			}
		})
	})
	if n > 4<<20 {
		t.Errorf("decoding allocated %d bytes", n)
	}
}

// Every tile-part costs fourteen bytes, and each buys the geometry of every
// component in its tile: 32 levels of 300 components is half a million
// resolutions and subbands a tile. That is counted across the tiles rather
// than tile by tile, or the work would grow with the tile count unchecked.
func TestTilesCannotEachBuyTheirOwnGeometry(t *testing.T) {
	data := manyComponents(300, 1, 65535, 2000)
	var err error
	var n uint64
	finishes(t, 20*time.Second, func() {
		n = allocated(func() { _, err = DecodeWithOptions(bytes.NewReader(data), &DecodeOptions{MaxMemory: 64 << 20}) })
	})
	if !errors.Is(err, ErrUnsupported) {
		t.Errorf("Decode: %v, want the memory limit to stop it", err)
	}
	if n > 256<<20 {
		t.Errorf("decoding allocated %d bytes under a 64 MiB limit", n)
	}
}

// Tile-part headers can override coding style and quantization per component;
// the tables for that must not cost every tile one pointer per component.
func TestTilePartsDoNotEachTableEveryComponent(t *testing.T) {
	data := manyComponents(16384, 2, 1, 4000)
	if n := allocated(func() { _, _ = DecodeConfig(bytes.NewReader(data)) }); n > 16<<20 {
		t.Errorf("reading the header allocated %d bytes", n)
	}
}

func TestSIZHasAtMost16384Components(t *testing.T) {
	cs := aCodestream(1, 1)
	cs.comps = slices.Repeat(cs.comps, 16385)
	if _, err := parseCodestream(writeCodestream(cs, []byte{0})); err == nil {
		t.Error("16,385 components were accepted")
	}
}

// The tests below fail only where an int is 32 bits: run them with GOARCH=386.

// Thirty-two decomposition levels shift by 32, and a band's offset by 2^31.
func TestGeometryArithmeticDoesNotWrap(t *testing.T) {
	for _, tt := range []struct {
		a    int
		n    uint
		want int
	}{
		{0, 32, 0}, {1, 32, 1}, {37, 32, 1}, {37, 31, 1}, {1<<31 - 1, 31, 1}, {1<<31 - 1, 32, 1}, {37, 5, 2},
	} {
		if got := ceilDivPow2(tt.a, tt.n); got != tt.want {
			t.Errorf("ceilDivPow2(%d, %d) = %d, want %d", tt.a, tt.n, got, tt.want)
		}
	}
	for _, tt := range []struct{ t, nb, ob, want int }{
		{0, 32, 1, 0}, {37, 32, 1, 0}, {37, 32, 0, 1}, {1<<31 - 1, 32, 1, 0}, {1<<31 - 1, 32, 0, 1}, {5, 1, 1, 2},
	} {
		if got := bandCoord(tt.t, tt.nb, tt.ob); got != tt.want {
			t.Errorf("bandCoord(%d, %d, %d) = %d, want %d", tt.t, tt.nb, tt.ob, got, tt.want)
		}
	}
}

func TestThirtyTwoLevelsDecode(t *testing.T) {
	cs := aCodestream(37, 29)
	cs.cod.levels = 32
	if _, err := Decode(bytes.NewReader(writeCodestream(cs, []byte{0}))); err != nil {
		t.Fatal(err)
	}
}

// A tile as wide as an int allows: the tile grid's arithmetic passes 2^31.
func TestTilesAsLargeAsAnIntAllows(t *testing.T) {
	cs := aCodestream(100, 100)
	cs.x0, cs.y0, cs.tx0, cs.ty0 = 1, 1, 1, 1
	cs.x1, cs.y1 = 101, 101
	cs.txs, cs.tys = 1<<31-1, 1<<31-1
	if _, err := Decode(bytes.NewReader(writeCodestream(cs, []byte{0}))); err != nil {
		t.Fatal(err)
	}
}

// A 32-bit component's level shift is 2^31.
func TestA32BitComponentIsShiftedToMidGrey(t *testing.T) {
	cs := aCodestream(2, 2)
	cs.comps[0].depth = 32
	img, err := Decode(bytes.NewReader(writeCodestream(cs, []byte{0})))
	if err != nil {
		t.Fatal(err)
	}
	if got := img.(*image.Gray16).Gray16At(0, 0).Y; got != 0x8000 {
		t.Errorf("a zero sample decodes to %#x, want 0x8000", got)
	}
}

// failAfter is a reader that fails once more than n bytes have been read.
type failAfter struct {
	r io.Reader
	n int
}

func (f *failAfter) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("read past the header")
	}
	if len(p) > f.n {
		p = p[:f.n]
	}
	n, err := f.r.Read(p)
	f.n -= n
	return n, err
}

// DecodeConfig needs the headers only, and a file can be large.
func TestDecodeConfigStopsAtTheFirstTilePart(t *testing.T) {
	cs := aCodestream(64, 64)
	data := writeCodestream(cs, make([]byte, 4<<20))
	headerEnd := bytes.Index(data, []byte{0xFF, 0x90})

	var cfg image.Config
	var err error
	n := allocated(func() { cfg, err = DecodeConfig(&failAfter{bytes.NewReader(data), 64 << 10}) })
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if cfg.Width != 64 || cfg.Height != 64 {
		t.Errorf("config says %dx%d", cfg.Width, cfg.Height)
	}
	if n > 256<<10 {
		t.Errorf("reading a %d-byte header allocated %d bytes", headerEnd, n)
	}

	// A JP2 the same, through the container.
	var buf bytes.Buffer
	if err := Encode(&buf, image.NewGray(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	jp2 := append(buf.Bytes(), make([]byte, 4<<20)...)
	if _, err := DecodeConfig(&failAfter{bytes.NewReader(jp2), 64 << 10}); err != nil {
		t.Errorf("DecodeConfig of a JP2: %v", err)
	}
}
