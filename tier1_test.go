package jpeg2000

import (
	"bytes"
	"flag"
	"image"
	"image/png"
	"math"
	"os"
	"testing"
)

func TestCodeblockRoundTrip(t *testing.T) {
	kinds := []bandKind{bandLL, bandHL, bandLH, bandHH}
	styles := []uint8{0, styleVertical, styleReset, styleSegment, styleVertical | styleReset | styleSegment}

	for _, kind := range kinds {
		for _, style := range styles {
			for range 40 {
				w, h := randomInt(20)+1, randomInt(20)+1
				spread := 1 << (randomInt(9) + 1)
				sparse := randomInt(2) == 0
				want := make([]int32, w*h)
				for i := range want {
					if sparse && randomInt(4) != 0 {
						continue
					}
					want[i] = int32(randomInt(spread)) - int32(spread/2)
				}

				enc, numbps := newCodeblockEncoder(w, h, kind, style,
					func(x, y int) int32 { return want[y*w+x] })
				data := enc.encodePasses(numbps)

				dec := &codeblockDecoder{
					block: newBlock(w, h, kind, style),
					mq:    newMQDecoder(data),
				}
				plane, passType := numbps-1, 2
				for plane >= 0 {
					switch passType {
					case 0:
						dec.significancePass(uint(plane))
					case 1:
						dec.refinementPass(uint(plane))
					default:
						dec.cleanupPass(uint(plane))
						if style&styleSegment != 0 {
							for range 4 {
								dec.mq.decode(ctxUniform)
							}
						}
					}
					if passType == 2 {
						plane, passType = plane-1, 0
					} else {
						passType++
					}
					if style&styleReset != 0 {
						dec.mq.reset()
					}
				}

				for y := range h {
					for x := range w {
						i := dec.index(x, y)
						got := int32(dec.mag[i])
						if dec.flags[i]&flagNegative != 0 {
							got = -got
						}
						if got != want[y*w+x] {
							t.Fatalf("band %d style %02x %dx%d numbps=%d: (%d,%d) = %d, want %d",
								kind, style, w, h, numbps, x, y, got, want[y*w+x])
						}
					}
				}
			}
		}
	}
}

func TestCodeblockAllZero(t *testing.T) {
	_, numbps := newCodeblockEncoder(8, 8, bandLL, 0, func(int, int) int32 { return 0 })
	if numbps != 0 {
		t.Errorf("numbps = %d, want 0", numbps)
	}
	if got := passCount(numbps); got != 0 {
		t.Errorf("passCount = %d, want 0", got)
	}
}

var update = flag.Bool("update", false, "rewrite testdata/vsc_written.j2k")

// The decoder meets OpenJPEG's encoder in the corpus; this is the other
// direction. vsc_written.j2k is what the encoder wrote under the vertically
// causal style, and testdata/generate.py checks OpenJPEG reads it back exactly.
func TestEncodeVerticallyCausal(t *testing.T) {
	const file = "testdata/vsc_written.j2k"
	raw, err := os.ReadFile("testdata/vsc.png")
	if err != nil {
		t.Fatal(err)
	}
	src, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}

	set := (*Options)(nil).settings()
	set.cbWidth, set.cbHeight = 16, 16
	cs := describe(src, set)
	cs.cod.cbStyle = styleVertical
	got, err := encodeCodestream(cs, extract(src, cs, false), set)
	if err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(file, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("wrote %d bytes that differ from the %d OpenJPEG was checked against", len(got), len(want))
	}
}

// The max-shift method of annex H scales a region's coefficients up past
// every other's, and tells the decoder only by how much: it knows the region
// by size, and scales it back down. OpenJPEG writes the RGN marker without
// scaling anything, so its files cannot show the decoder does; this one is
// built here, with the left half of every subband of the first component in
// the region, and the RGN marker in either header.
func TestRegionOfInterest(t *testing.T) {
	raw, err := os.ReadFile("testdata/vsc.png")
	if err != nil {
		t.Fatal(err)
	}
	src, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	cs := describe(src, (*Options)(nil).settings())
	planes := extract(src, cs, false)
	comps := make([]*tileComponent, len(cs.comps))
	for c := range comps {
		if comps[c], err = buildTileComponent(cs, nil, c, 0, 0, cs.x1, cs.y1, nil); err != nil {
			t.Fatal(err)
		}
		analyseTile(comps[c], planes[c])
		comps[c].quant = &cs.qcd
	}
	cs.qcd = quantizationFor(cs, 0)
	raiseGuardBits(cs, comps)

	// The shift is the bit-planes the largest coefficient outside the region takes.
	inRegion := func(b *band, i int) bool { return i%b.width() < b.width()/2 }
	shift := 0
	for b := range comps[0].bands() {
		for i, v := range b.coeff {
			if !inRegion(b, i) {
				shift = max(shift, bits32(uint32(math.Abs(v))))
			}
		}
	}
	for b := range comps[0].bands() {
		for i := range b.coeff {
			if inRegion(b, i) {
				b.coeff[i] = math.Ldexp(b.coeff[i], shift)
			}
		}
	}
	for c, tc := range comps {
		for b := range tc.bands() {
			exp, _ := cs.qcd.stepFor(b.quantIdx, cs.cod.levels, b.nb)
			mb := cs.qcd.guard + exp - 1
			if c == 0 {
				mb += shift
			}
			for p := range b.precincts {
				if err := encodePrecinct(&b.precincts[p], b, mb, 0); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	data, err := writePackets(nil, comps)
	if err != nil {
		t.Fatal(err)
	}

	rgn := []byte{0, 0, byte(shift)} // component 0, max-shift
	for _, where := range []string{"main header", "tile-part header"} {
		t.Run(where, func(t *testing.T) {
			m, tilePart := &markers{}, &markers{}
			cs.writeMainHeader(m)
			if where == "main header" {
				m.segment(mRGN, rgn)
			} else {
				tilePart.segment(mRGN, rgn)
			}
			sot := &markers{}
			sot.u16(0)
			sot.u32(12 + len(tilePart.out) + 2 + len(data))
			sot.u8(0)
			sot.u8(1)
			m.segment(mSOT, sot.out)
			m.out = append(m.out, tilePart.out...)
			m.u16(mSOD)
			m.out = append(m.out, data...)
			m.u16(mEOC)

			img, err := Decode(bytes.NewReader(m.out))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(img.(*image.RGBA).Pix, src.(*image.RGBA).Pix) {
				t.Errorf("a shift of %d: the picture differs", shift)
			}
		})
	}
}
