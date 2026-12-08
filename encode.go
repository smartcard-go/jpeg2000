package jpeg2000

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
)

// Options configures [Encode]. The zero value, which a nil *Options also means,
// writes a lossless JP2: the reversible 5/3 wavelet with the reversible colour
// transform, five decomposition levels and 64 by 64 code-blocks.
type Options struct {
	// Levels is 1 to 32; 0 means five. Past about ten the extra levels are empty.
	Levels int

	// Each must be a power of two from 4 to 1024, their product at most 4096; 0 means 64.
	CodeblockWidth, CodeblockHeight int

	// Quality is 1 (small and coarse) to 100; 0 encodes losslessly. The scale is
	// calibrated on the error rather than a file size: the quantization steps halve
	// every sixteen points, which on an ordinary photograph runs from about 29 dB
	// PSNR at 1 to 53 dB at 100. The top of the scale is not the economical end — a
	// lossless encode is often smaller and exact. The README tabulates the scale.
	Quality int

	// Codestream writes the bare .j2k framing. The container is the better default:
	// it carries the colourspace, says which component is opacity, and whether the
	// colour is premultiplied by it; a bare codestream's is taken to be straight.
	Codestream bool
}

const (
	defaultLevels        = 5
	defaultCodeblockSize = 64
)

// settings is Options with every zero value already resolved.
type settings struct {
	levels            int
	cbWidth, cbHeight int
	quality           int
	codestream        bool
}

func (o *Options) settings() settings {
	s := settings{
		levels:   defaultLevels,
		cbWidth:  defaultCodeblockSize,
		cbHeight: defaultCodeblockSize,
	}
	if o == nil {
		return s
	}
	if o.Levels != 0 {
		s.levels = o.Levels
	}
	if o.CodeblockWidth != 0 {
		s.cbWidth = o.CodeblockWidth
	}
	if o.CodeblockHeight != 0 {
		s.cbHeight = o.CodeblockHeight
	}
	s.quality, s.codestream = o.Quality, o.Codestream
	return s
}

func (s settings) lossless() bool { return s.quality == 0 }

// check refuses settings the codestream syntax cannot express, so a bad one is a
// clear error rather than an unreadable file.
func (s settings) check() error {
	if s.levels < 0 || s.levels > 32 {
		return fmt.Errorf("jpeg2000: %d decomposition levels", s.levels)
	}
	if s.quality < 0 || s.quality > 100 {
		return fmt.Errorf("jpeg2000: quality %d: the range is 1 to 100, or 0 for lossless", s.quality)
	}
	for _, v := range [2]int{s.cbWidth, s.cbHeight} {
		if v < 4 || v > 1024 || v&(v-1) != 0 {
			return fmt.Errorf("jpeg2000: code-block size %d by %d: each side must be a power of two from 4 to 1024",
				s.cbWidth, s.cbHeight)
		}
	}
	if s.cbWidth*s.cbHeight > 4096 {
		return fmt.Errorf("jpeg2000: code-block size %d by %d: at most 4096 coefficients", s.cbWidth, s.cbHeight)
	}
	return nil
}

// Encode is lossless by default: what [Decode] reads back is the picture that
// went in, sample for sample. A greyscale image is written as one component, a
// colour one as three through the colour transform, and a picture with any
// transparent pixel gains a fourth the JP2 header names as opacity — opacity
// the colour is premultiplied by when the picture's colour model is
// color.RGBAModel or color.RGBA64Model, as for image.RGBA and image.RGBA64.
// Components of more than eight bits keep sixteen.
func Encode(w io.Writer, img image.Image, opts *Options) error {
	if img == nil {
		return errors.New("jpeg2000: no image")
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return errors.New("jpeg2000: empty image")
	}
	set := opts.settings()
	if err := set.check(); err != nil {
		return err
	}
	// A picture is measured before it is touched: describing one walks every pixel
	// and holding one costs a plane per component, so the ceiling is applied here
	// first, on the two numbers in the bounds.
	if b.Dx() > maxSamples/b.Dy() {
		return fmt.Errorf("%w: a %d by %d image", ErrUnsupported, b.Dx(), b.Dy())
	}

	cs := describe(img, set)
	if n := len(cs.comps); b.Dx()*b.Dy() > maxSamples/n {
		return fmt.Errorf("%w: %d components of a %d by %d image", ErrUnsupported, n, b.Dx(), b.Dy())
	}
	// Un-premultiplying a translucent pixel loses what its colour had below its
	// opacity, so a premultiplied picture is written as it is — in a JP2, which
	// can say so.
	premultiplied := !set.codestream && len(cs.comps) == 4 &&
		(img.ColorModel() == color.RGBAModel || img.ColorModel() == color.RGBA64Model)
	stream, err := encodeCodestream(cs, extract(img, cs, premultiplied), set)
	if err != nil {
		return err
	}
	if set.codestream {
		_, err = w.Write(stream)
		return err
	}
	_, err = w.Write(wrapJP2(cs, stream, premultiplied))
	return err
}

func describe(img image.Image, set settings) *codestream {
	b := img.Bounds()
	depth := 8
	switch img.ColorModel() {
	case color.Gray16Model, color.RGBA64Model, color.NRGBA64Model:
		depth = 16
	}
	n := 3
	switch img.ColorModel() {
	case color.GrayModel, color.Gray16Model:
		n = 1
	}
	if !opaque(img) {
		n++
	}

	comps := make([]component, n)
	for i := range comps {
		comps[i] = component{depth: depth, dx: 1, dy: 1}
	}
	return &codestream{
		x1: b.Dx(), y1: b.Dy(), txs: b.Dx(), tys: b.Dy(),
		comps: comps,
		cod: codingStyle{
			progression: progLRCP,
			layers:      1,
			mct:         n >= 3,
			levels:      set.levels,
			xcb:         uint(intLog2(set.cbWidth)),
			ycb:         uint(intLog2(set.cbHeight)),
			reversible:  set.lossless(),
		},
		tiles: map[int]*tile{},
	}
}

// extract pulls out one plane per component, DC level shifted and through the
// component transform, which is the form the wavelet takes. The colour is
// straight unless premultiplied says to keep it multiplied by the opacity.
func extract(img image.Image, cs *codestream, premultiplied bool) []*plane[float64] {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	n := len(cs.comps)
	depth := cs.comps[0].depth
	grey := n < 3
	alpha := n == 2 || n == 4

	planes := make([]*plane[float64], n)
	for i := range planes {
		planes[i] = newPlane[float64](0, 0, w, h)
	}

	// The DC level shift of G.1 centres an unsigned component on zero.
	shift := float64(int(1) << (depth - 1))
	scale := func(v uint32) float64 {
		if depth == 16 {
			return float64(v)
		}
		return float64((v*255 + 32767) / 65535)
	}
	colour := func(px color.Color) (r, g, b uint32) {
		if premultiplied {
			r, g, b, _ = px.RGBA()
			return r, g, b
		}
		c := nrgba64(px)
		return uint32(c.R), uint32(c.G), uint32(c.B)
	}
	for y := range h {
		for x := range w {
			px := img.At(b.Min.X+x, b.Min.Y+y)
			if grey {
				y16, _ := color.Gray16Model.Convert(px).(color.Gray16)
				*planes[0].at(x, y) = scale(uint32(y16.Y)) - shift
			} else {
				r, g, b := colour(px)
				*planes[0].at(x, y) = scale(r) - shift
				*planes[1].at(x, y) = scale(g) - shift
				*planes[2].at(x, y) = scale(b) - shift
			}
			if alpha {
				_, _, _, a := px.RGBA()
				*planes[n-1].at(x, y) = scale(a) - shift
			}
		}
	}
	if cs.cod.mct {
		if cs.cod.reversible {
			forwardRCT(planes, w, h)
		} else {
			forwardICT(planes, w, h)
		}
	}
	return planes
}

// nrgba64 takes a colour apart without going through color.NRGBA64Model, which
// reaches every colour through the premultiplied RGBA and divides the alpha back
// out: a half-opaque pixel comes back rounded and a fully transparent one black.
func nrgba64(c color.Color) color.NRGBA64 {
	switch c := c.(type) {
	case color.NRGBA64:
		return c
	case color.NRGBA:
		return color.NRGBA64{
			R: uint16(c.R) * 0x101,
			G: uint16(c.G) * 0x101,
			B: uint16(c.B) * 0x101,
			A: uint16(c.A) * 0x101,
		}
	}
	out, _ := color.NRGBA64Model.Convert(c).(color.NRGBA64)
	return out
}

func opaque(img image.Image) bool {
	if o, ok := img.(interface{ Opaque() bool }); ok {
		return o.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a != 0xFFFF {
				return false
			}
		}
	}
	return true
}

// forwardRCT is the reversible colour transform (G-4): a luminance that is the
// rounded average and two colour differences, all three reconstructible exactly.
func forwardRCT(planes []*plane[float64], w, h int) {
	for y := range h {
		for x := range w {
			r, g, b := *planes[0].at(x, y), *planes[1].at(x, y), *planes[2].at(x, y)
			*planes[0].at(x, y) = floorDivFloat(r+2*g+b, 4)
			*planes[1].at(x, y) = b - g
			*planes[2].at(x, y) = r - g
		}
	}
}

// floorDivFloat divides towards negative infinity, matching the specified floor().
func floorDivFloat(a float64, b int64) float64 {
	return float64(floorDiv(int64(a), b))
}

// forwardICT is the irreversible colour transform (G-2), the luminance and two
// chrominances of ITU-R BT.601. It goes with the irreversible wavelet.
func forwardICT(planes []*plane[float64], w, h int) {
	for y := range h {
		for x := range w {
			r, g, b := *planes[0].at(x, y), *planes[1].at(x, y), *planes[2].at(x, y)
			*planes[0].at(x, y) = 0.299*r + 0.587*g + 0.114*b
			*planes[1].at(x, y) = -0.16875*r - 0.33126*g + 0.5*b
			*planes[2].at(x, y) = 0.5*r - 0.41869*g - 0.08131*b
		}
	}
}

func encodeCodestream(cs *codestream, planes []*plane[float64], set settings) ([]byte, error) {
	comps := make([]*tileComponent, len(cs.comps))
	for c := range cs.comps {
		tc, err := buildTileComponent(cs, nil, c, 0, 0, cs.x1, cs.y1, nil)
		if err != nil {
			return nil, err
		}
		analyseTile(tc, planes[c])
		comps[c] = tc
	}

	cs.qcd = quantizationFor(cs, set.quality)
	for _, tc := range comps {
		tc.quant = &cs.qcd
	}
	if !cs.cod.reversible {
		quantize(cs, comps)
	}
	// The exponents have to leave room for what the wavelet actually produced, which
	// is only known once it has run.
	raiseGuardBits(cs, comps)
	if err := encodeBands(cs, comps); err != nil {
		return nil, err
	}

	data, err := writePackets(nil, comps)
	if err != nil {
		return nil, err
	}
	m := &markers{}
	cs.writeMainHeader(m)
	m.writeTilePart(0, data)
	m.u16(mEOC)
	return m.out, nil
}

// analyseTile decomposes the plane, takes the three high-pass bands out of it,
// and what is left becomes the plane of the level below (F.4.2).
func analyseTile(tc *tileComponent, samples *plane[float64]) {
	cur := samples
	for r := len(tc.res) - 1; r >= 1; r-- {
		decompose(cur, tc.style.reversible)
		res := &tc.res[r]
		for bi := range res.bands {
			b := &res.bands[bi]
			out := newPlane[float64](b.x0, b.y0, b.x1, b.y1)
			deinterleave(cur, b.kind, out)
			b.coeff = out.data
		}
		low := newPlane[float64](tc.res[r-1].x0, tc.res[r-1].y0, tc.res[r-1].x1, tc.res[r-1].y1)
		deinterleave(cur, bandLL, low)
		cur = low
	}
	if len(tc.res[0].bands) > 0 {
		tc.res[0].bands[0].coeff = cur.data
	}
}

// quantizationFor: on the reversible path the exponents only say how many
// magnitude bit-planes each subband has room for (E.1). On the irreversible one
// they carry the step sizes of E-3 — the same error budget divided by the
// subband's synthesis norm, so a step's worth of error costs the picture the
// same wherever it happens.
func quantizationFor(cs *codestream, quality int) quantization {
	q := quantization{style: 0, guard: 2}
	var budget float64
	if !cs.cod.reversible {
		// The budget is a step in sample units, contributing budget^2/12 to the mean
		// squared error. The real error is smaller: most coefficients fall in the deadzone.
		q.style = 2
		budget = math.Ldexp(1, cs.comps[0].depth-8) * math.Exp2(float64(100-quality)/16)
	}

	for r := range cs.cod.levels + 1 {
		kinds := []bandKind{bandLL}
		if r > 0 {
			kinds = []bandKind{bandHL, bandLH, bandHH}
		}
		for _, kind := range kinds {
			gain := bandGain(kind)
			if q.style == 0 {
				q.exponents = append(q.exponents, cs.comps[0].depth+gain)
				q.mantissas = append(q.mantissas, 0)
				continue
			}
			nb := cs.cod.levels - r + 1
			if r == 0 {
				nb = cs.cod.levels
			}
			exp, mant := stepSize(budget/bandNorm(kind, nb), cs.comps[0].depth+gain)
			q.exponents = append(q.exponents, exp)
			q.mantissas = append(q.mantissas, mant)
		}
	}
	return q
}

// stepSize expresses a step in the exponent and mantissa of E-3:
//
//	step = 2^(rb-exp) * (1 + mant/2^11)
func stepSize(step float64, rb int) (exp, mant int) {
	frac := math.Ldexp(step, -rb)
	exp = -int(math.Floor(math.Log2(frac)))
	mant = int(math.Round((math.Ldexp(frac, exp) - 1) * 2048))
	if mant >= 2048 {
		exp, mant = exp-1, 0
	}
	// The segment carries five bits of exponent and eleven of mantissa, but Mb —
	// guard bits plus exponent, less one (E-2) — has to stay within the 31
	// bit-planes a decoder reads whatever guard bits raiseGuardBits adds. Only a
	// band many levels deeper than the picture is wide comes near that: its norm
	// is measured on a signal far longer than the picture, and overstated.
	return min(max(exp, 0), 32-maxGuardBits), min(max(mant, 0), 2047)
}

// maxGuardBits is the most the three bits of Sqcd hold.
const maxGuardBits = 7

// quantize is the deadzone quantizer of E.1: the interval about zero is twice as
// wide as the others, so a coefficient has to earn its first bit-plane.
func quantize(cs *codestream, comps []*tileComponent) {
	for _, tc := range comps {
		for b := range tc.bands() {
			exp, mant := tc.quant.stepFor(b.quantIdx, tc.style.levels, b.nb)
			step := math.Ldexp(1+float64(mant)/2048, cs.comps[0].depth+bandGain(b.kind)-exp)
			for i, v := range b.coeff {
				b.coeff[i] = math.Trunc(v / step)
			}
		}
	}
}

// raiseGuardBits widens Mb until every subband's largest coefficient fits in the
// bit-planes E-2 allows it.
func raiseGuardBits(cs *codestream, comps []*tileComponent) {
	q := &cs.qcd
	for _, tc := range comps {
		for b := range tc.bands() {
			need := 0
			for _, v := range b.coeff {
				need = max(need, bits32(uint32(math.Abs(v))))
			}
			for q.guard < maxGuardBits && q.guard+q.exponents[b.quantIdx]-1 < need {
				q.guard++
			}
		}
	}
}

func encodeBands(cs *codestream, comps []*tileComponent) error {
	for _, tc := range comps {
		for b := range tc.bands() {
			exp, _ := tc.quant.stepFor(b.quantIdx, tc.style.levels, b.nb)
			mb := tc.quant.guard + exp - 1
			for pi := range b.precincts {
				if err := encodePrecinct(&b.precincts[pi], b, mb, cs.cod.cbStyle); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func encodePrecinct(p *precinct, b *band, mb int, style uint8) error {
	p.inclusionEnc = newTagTreeEncoder(p.w, p.h)
	p.zeroBitsEnc = newTagTreeEncoder(p.w, p.h)
	bw := b.width()

	for k := range p.blocks {
		blk := &p.blocks[k]
		x, y := k%p.w, k/p.w
		w, h := blk.x1-blk.x0, blk.y1-blk.y0
		if w <= 0 || h <= 0 {
			continue
		}
		enc, numbps := newCodeblockEncoder(w, h, b.kind, style, func(cx, cy int) int32 {
			return int32(b.coeff[(blk.y0-b.y0+cy)*bw+blk.x0-b.x0+cx])
		})
		switch {
		case numbps > mb:
			return fmt.Errorf("jpeg2000: a subband coefficient needs %d bit-planes, and the header allows %d",
				numbps, mb)
		case numbps == 0:
			// Nothing to say: the block is left out of the packet, which is what an
			// inclusion value past the layer means.
			p.inclusionEnc.set(x, y, 1)
			continue
		}
		blk.zeroPlanes = mb - numbps
		blk.passes = passCount(numbps)
		blk.data = enc.encodePasses(numbps)
		blk.lblock = 3
		p.inclusionEnc.set(x, y, 0)
		p.zeroBitsEnc.set(x, y, blk.zeroPlanes)
	}

	p.inclusionEnc.build()
	p.zeroBitsEnc.build()
	return nil
}

// JP2 container boxes (annex I).
const (
	boxFileType = 0x66747970 // "ftyp"
	boxImageHdr = 0x69686472 // "ihdr"
	brandJP2    = 0x6A703220 // "jp2 "
)

func wrapJP2(cs *codestream, stream []byte, premultiplied bool) []byte {
	var out []byte
	box := func(typ uint32, body []byte) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(len(body)+8))
		b = binary.BigEndian.AppendUint32(b, typ)
		return append(b, body...)
	}
	out = append(out, box(boxSignature, []byte{0x0D, 0x0A, 0x87, 0x0A})...)

	ftyp := binary.BigEndian.AppendUint32(nil, brandJP2)
	ftyp = binary.BigEndian.AppendUint32(ftyp, 0) // minor version
	ftyp = binary.BigEndian.AppendUint32(ftyp, brandJP2)
	out = append(out, box(boxFileType, ftyp)...)

	n := len(cs.comps)
	ihdr := binary.BigEndian.AppendUint32(nil, uint32(cs.y1))
	ihdr = binary.BigEndian.AppendUint32(ihdr, uint32(cs.x1))
	ihdr = binary.BigEndian.AppendUint16(ihdr, uint16(n))
	ihdr = append(ihdr,
		byte(cs.comps[0].depth-1),
		7, // compression type: the only one JP2 defines
		0, // colourspace is known
		0, // no intellectual property box
	)
	header := box(boxImageHdr, ihdr)

	colour := csSRGB
	if n < 3 {
		colour = csGreyscale
	}
	colr := []byte{1, 0, 0} // enumerated method, no precedence, exact
	colr = binary.BigEndian.AppendUint32(colr, uint32(colour))
	header = append(header, box(boxColour, colr)...)

	if n == 2 || n == 4 {
		// The last component is opacity, and applies to the whole image: type 1, or 2
		// if the colour is premultiplied by it.
		cdef := binary.BigEndian.AppendUint16(nil, uint16(n))
		for i := range n {
			typ, assoc := 0, i+1
			if i == n-1 {
				typ, assoc = 1, 0
				if premultiplied {
					typ = 2
				}
			}
			cdef = binary.BigEndian.AppendUint16(cdef, uint16(i))
			cdef = binary.BigEndian.AppendUint16(cdef, uint16(typ))
			cdef = binary.BigEndian.AppendUint16(cdef, uint16(assoc))
		}
		header = append(header, box(boxChannelDef, cdef)...)
	}
	out = append(out, box(boxHeader, header)...)
	return append(out, box(boxContiguous, stream)...)
}
