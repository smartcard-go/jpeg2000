package jpeg2000

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"maps"
	"math"
	"reflect"
	"slices"
)

// DefaultMaxMemory is the memory budget of [Decode], and so of image.Decode:
// enough for a 12-megapixel colour picture, or a 4K digital cinema frame.
const DefaultMaxMemory = 256 << 20

// DecodeOptions configures [DecodeWithOptions]. The zero value, which a nil
// *DecodeOptions also means, decodes as [Decode] does.
type DecodeOptions struct {
	// MaxMemory bounds what decoding may allocate, in bytes; 0 means
	// DefaultMaxMemory. A JPEG 2000 header is a hundred-odd bytes however large
	// the picture it describes, so a picture that would take more is refused —
	// with an error wrapping ErrUnsupported, before any of it is allocated.
	//
	// Decoding holds four bytes for every sample of every component (eight for a
	// component deeper than sixteen bits), the picture it returns, the
	// precincts and code-blocks of every tile, and while a tile is decoded the
	// transform planes of one of its components, about five bytes a sample. A
	// colour picture comes to some 21 bytes a pixel. The input, and what is
	// copied out of it, is not counted.
	MaxMemory int64
}

// Decode decodes a JPEG 2000 codestream or JP2 file within DefaultMaxMemory.
// image.Decode reaches it through the formats this package registers.
func Decode(r io.Reader) (image.Image, error) {
	return DecodeWithOptions(r, nil)
}

// DecodeWithOptions is [Decode] with the limits opts sets.
func DecodeWithOptions(r io.Reader, opts *DecodeOptions) (image.Image, error) {
	limit := int64(DefaultMaxMemory)
	if opts != nil {
		if opts.MaxMemory < 0 {
			return nil, fmt.Errorf("jpeg2000: a memory limit of %d bytes", opts.MaxMemory)
		}
		if opts.MaxMemory > 0 {
			limit = opts.MaxMemory
		}
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: input exceeds memory limit of %d bytes", ErrLimitExceeded, limit)
	}
	return decodeBytes(data, opts)
}

// maxConfigBytes bounds the header bytes DecodeConfig will read before refusing
// an input, preventing unbounded memory growth on hostile streams.
const maxConfigBytes = 4 << 20

// DecodeConfig reads a JPEG 2000 image's dimensions and colour model without
// decoding it. It reads no further than the codestream's first tile-part.
func DecodeConfig(r io.Reader) (image.Config, error) {
	// The headers are read a little more at a time until they are all there,
	// rather than the file to its end; what has been read cannot always tell a
	// truncated header from a bad one, so a bad one is reported at the end.
	var data []byte
	for chunk := 4 << 10; ; chunk *= 2 {
		rem := maxConfigBytes - len(data)
		if rem <= 0 {
			return image.Config{}, fmt.Errorf("%w: headers exceed %d bytes", ErrLimitExceeded, maxConfigBytes)
		}
		step := min(chunk, rem)
		n := len(data)
		data = append(data, make([]byte, step)...)
		m, err := io.ReadFull(r, data[n:])
		data = data[:n+m]
		all := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !all {
			return image.Config{}, err
		}
		cfg, done, err := readConfig(data)
		if done || all {
			return cfg, err
		}
	}
}

// readConfig reports whether data holds all of the headers: the container's
// boxes up to the codestream, and the codestream's main header up to its first
// tile-part or end.
func readConfig(data []byte) (cfg image.Config, done bool, err error) {
	ct := parseContainer(data)
	if err := ct.check(); err != nil {
		return image.Config{}, true, err
	}
	cs, pos, err := parseMainHeader(ct.codestream)
	if err != nil {
		return image.Config{}, false, err
	}
	return image.Config{
		Width:      cs.x1 - cs.x0,
		Height:     cs.y1 - cs.y0,
		ColorModel: ct.layout(cs.comps).model(deepComponents(cs)),
	}, pos+1 < len(ct.codestream), nil
}

func decodeBytes(data []byte, opts *DecodeOptions) (image.Image, error) {
	ct := parseContainer(data)
	if err := ct.check(); err != nil {
		return nil, err
	}
	cs, err := parseCodestream(ct.codestream)
	if err != nil {
		return nil, err
	}
	if len(cs.tiles) == 0 {
		return nil, errors.New("jpeg2000: codestream carries no tile data")
	}
	// float32 holds the 5/3 filter's integers exactly for components of up to
	// sixteen bits, and the 9/7 filter's values as precisely as OpenJPEG does.
	if slices.ContainsFunc(cs.comps, func(c component) bool { return c.depth > 16 }) {
		return decodePicture[float64](cs, ct.layout(cs.comps), opts.budget())
	}
	return decodePicture[float32](cs, ct.layout(cs.comps), opts.budget())
}

func decodePicture[T sample](cs *codestream, ch channels, bud *budget) (image.Image, error) {
	// The picture and a plane per component are held throughout, so they are
	// charged before anything is allocated.
	w, h := int64(cs.x1-cs.x0), int64(cs.y1-cs.y0)
	if err := bud.takeArea(w, h, ch.pixelBytes(deepComponents(cs)), fmt.Sprintf("a %d by %d picture", w, h)); err != nil {
		return nil, err
	}
	planes := make([]*plane[T], len(cs.comps))
	for c, comp := range cs.comps {
		p, err := takePlane[T](bud, "the component planes",
			ceilDiv(cs.x0, comp.dx), ceilDiv(cs.y0, comp.dy), ceilDiv(cs.x1, comp.dx), ceilDiv(cs.y1, comp.dy))
		if err != nil {
			return nil, err
		}
		planes[c] = p
	}

	// A tile the codestream never mentions stays at zero, and their order does not
	// matter; parseCodestream has already refused any index outside the grid.
	tiles := slices.Sorted(maps.Keys(cs.tiles))
	comps := make([]*tileComponent, len(cs.comps))
	for _, idx := range tiles {
		if err := decodeTile(cs, cs.tiles[idx], idx, planes, comps, bud); err != nil {
			return nil, err
		}
	}
	return toImage(cs, planes, ch)
}

// budget is what is left of DecodeOptions.MaxMemory. The encoder, which builds
// the same geometry from a picture it was handed, passes a nil one.
type budget struct{ left int64 }

func (o *DecodeOptions) budget() *budget {
	limit := int64(DefaultMaxMemory)
	if o != nil && o.MaxMemory != 0 {
		limit = o.MaxMemory
	}
	// Nothing longer than an int can be allocated, and capping the limit there
	// keeps every length it lets through in range on a 32-bit platform.
	return &budget{left: min(limit, math.MaxInt)}
}

// take charges n things of size bytes each, or refuses them if that is more than
// is left.
func (b *budget) take(n, size int64, what string) error {
	if b == nil {
		return nil
	}
	if n < 0 || size <= 0 || n > b.left/size {
		return fmt.Errorf("%w: %s would take more than the %d bytes left of the memory limit (DecodeOptions.MaxMemory)",
			ErrLimitExceeded, what, b.left)
	}
	b.left -= n * size
	return nil
}

// takeArea charges w*h things of size bytes each without overflowing int64.
func (b *budget) takeArea(w, h, size int64, what string) error {
	if b == nil {
		return nil
	}
	if w < 0 || h < 0 || size <= 0 {
		return fmt.Errorf("%w: %s has invalid dimensions", ErrLimitExceeded, what)
	}
	if w > 0 && h > b.left/size/w {
		return fmt.Errorf("%w: %s would take more than the %d bytes left of the memory limit (DecodeOptions.MaxMemory)",
			ErrLimitExceeded, what, b.left)
	}
	b.left -= w * h * size
	return nil
}

func (b *budget) give(n, size int64) {
	if b != nil {
		b.left += n * size
	}
}

func sizeOf[T any]() int64 { return int64(reflect.TypeFor[T]().Size()) }

func takePlane[T sample](bud *budget, what string, x0, y0, x1, y1 int) (*plane[T], error) {
	w, h := int64(max(0, x1-x0)), int64(max(0, y1-y0))
	if err := bud.takeArea(w, h, sizeOf[T](), what); err != nil {
		return nil, err
	}
	return newPlane[T](x0, y0, x1, y1), nil
}

// decodeTile decodes one tile into the component planes. comps is room for its
// tile-components, one per component.
//
// The geometry a tile builds stays charged to the budget once the tile is done:
// a tile-part costs fourteen bytes and can buy the geometry of 16384
// components, so the work would otherwise grow with the tile count unchecked.
// The transform planes are handed back.
func decodeTile[T sample](cs *codestream, t *tile, idx int, planes []*plane[T], comps []*tileComponent, bud *budget) error {
	tx0, ty0, tx1, ty1 := cs.tileBounds(idx)
	clear(comps)
	empty := true
	for c, comp := range cs.comps {
		// A component sampled more sparsely than the tile is wide can have no sample
		// in it, and then has no geometry and no packets either.
		if ceilDiv(tx1, comp.dx) <= ceilDiv(tx0, comp.dx) || ceilDiv(ty1, comp.dy) <= ceilDiv(ty0, comp.dy) {
			continue
		}
		tc, err := buildTileComponent(cs, t, c, tx0, ty0, tx1, ty1, bud)
		if err != nil {
			return err
		}
		comps[c], empty = tc, false
	}
	if empty {
		return nil
	}

	if err := decodePackets(cs, t, comps, bud); err != nil {
		return err
	}

	for c, tc := range comps {
		// A tile-component no packet gave any data to stays at zero, which is what
		// its inverse transform would come to.
		if tc == nil || !tc.hasData() {
			continue
		}
		samples, err := reconstruct[T](tc, cs.comps[c].depth, bud)
		if err != nil {
			return err
		}
		p := planes[c]
		for y := max(samples.y0, p.y0); y < min(samples.y1, p.y1); y++ {
			for x := max(samples.x0, p.x0); x < min(samples.x1, p.x1); x++ {
				*p.at(x, y) = *samples.at(x, y)
			}
		}
		bud.give(int64(len(samples.data)), sizeOf[T]())
	}

	// The multiple component transform couples the first three components, so it
	// runs after every one has been reconstructed.
	if cs.styleFor(t, 0).mct && len(comps) >= 3 {
		return inverseMCT(cs, t, planes, tx0, ty0, tx1, ty1)
	}
	return nil
}

// decodeBand decodes the code-blocks of a subband that carry data, and hands
// each coefficient to put at its subband coordinates.
func decodeBand(tc *tileComponent, b *band, depth int, put func(x, y int, v float64)) error {
	exp, mant := tc.quant.stepFor(b.quantIdx, tc.style.levels, b.nb)
	// Mb, the number of magnitude bit-planes (E-2).
	mb := tc.quant.guard + exp - 1
	if mb < 1 || mb > 31 {
		return fmt.Errorf("jpeg2000: %d magnitude bit-planes", mb)
	}
	// A region of interest is coded that many planes again above the rest (H.1).
	if mb += tc.roiShift; mb > 31 {
		return fmt.Errorf("%w: a region of interest shifted to %d magnitude bit-planes", ErrUnsupported, mb)
	}
	// The dequantization step for the irreversible path (E-3).
	var step float64
	if !tc.style.reversible {
		step = math.Ldexp(1+float64(mant)/2048, depth+bandGain(b.kind)-exp)
	}
	for blk := range b.codeblocks() {
		if blk.included && blk.passes > 0 {
			decodeCodeblock(blk, b.kind, mb, tc, step, put)
		}
	}
	return nil
}

// bandGain is log2 of the nominal gain of a subband (table E.1).
func bandGain(k bandKind) int {
	switch k {
	case bandLL:
		return 0
	case bandHH:
		return 2
	default:
		return 1
	}
}

func decodeCodeblock(blk *codeblock, kind bandKind, mb int, tc *tileComponent, step float64, put func(x, y int, v float64)) {
	w, h := blk.x1-blk.x0, blk.y1-blk.y0
	if w <= 0 || h <= 0 {
		return
	}
	numbps := mb - blk.zeroPlanes
	if numbps <= 0 {
		return
	}
	// The coder starts on each codeword segment as the passes reach it.
	d := &codeblockDecoder{
		block: newBlock(w, h, kind, tc.style.cbStyle),
		mq:    newMQDecoder(nil),
	}

	last, endedOnSignificance := d.decodePasses(numbps, blk)
	d.writeInto(blk, last, endedOnSignificance, tc.roiShift, step, tc.style.reversible, put)
}

// decodePasses reports the last bit-plane reached and whether the passes stopped
// on a significance pass, which leaves the already-significant coefficients a
// plane staler than the rest.
func (d *codeblockDecoder) decodePasses(numbps int, blk *codeblock) (last int, endedOnSignificance bool) {
	last, lastKind := numbps-1, passCleanup
	start, ends := 0, blk.ends
	i := 0
	for plane, kind := range codingPasses(numbps) {
		if i == blk.passes {
			break
		}
		if i == 0 || terminates(d.style, i-1) {
			// The segment this pass opens runs to where it ended, or to the end of the
			// data if it has not.
			end := len(blk.data)
			if len(ends) > 0 {
				end, ends = ends[0], ends[1:]
			}
			if d.bypass = bypassed(d.style, i); d.bypass {
				d.raw = rawDecoder{data: blk.data[start:end]}
			} else {
				d.mq.restart(blk.data[start:end])
			}
			start = end
		}
		last, lastKind, i = plane, kind, i+1

		switch kind {
		case passSignificance:
			d.significancePass(uint(plane))
		case passRefinement:
			d.refinementPass(uint(plane))
		case passCleanup:
			d.cleanupPass(uint(plane))
			if d.style&styleSegment != 0 {
				// The four segmentation-symbol bits are consumed to stay in step but not
				// checked: a code-block whose passes were truncated away would fail the check
				// while decoding perfectly well.
				for range 4 {
					d.mq.decode(ctxUniform)
				}
			}
		}
		if d.style&styleReset != 0 {
			d.mq.reset()
		}
	}
	return last, lastKind == passSignificance
}

// A coefficient's magnitude is only known down to the bit-plane that last
// touched it, so the reconstruction adds half of that plane's weight — the
// mid-point of the interval still open — and one the last pass skipped is a
// plane staler still. One as large as the region-of-interest shift lies in the
// region, which the encoder scaled up past the background, and comes back down
// by the shift; the planes it had below the background's are known to be zero
// (H.2).
func (d *codeblockDecoder) writeInto(blk *codeblock, last int, endedOnSignificance bool, roiShift int, step float64, reversible bool, put func(x, y int, v float64)) {
	for y := range d.h {
		for x := range d.w {
			i := d.index(x, y)
			m := d.mag[i]
			if m == 0 {
				continue
			}
			p := last
			if endedOnSignificance && d.flags[i]&flagVisited == 0 {
				p++
			}
			if roiShift > 0 && m >= 1<<roiShift {
				m >>= roiShift
				p = max(p-roiShift, 0)
			}
			v := float64(m)
			if reversible {
				if p > 0 {
					v += float64(uint32(1) << uint(p-1))
				}
			} else {
				v = (v + math.Ldexp(1, p-1)) * step
			}
			if d.flags[i]&flagNegative != 0 {
				v = -v
			}
			put(blk.x0+x, blk.y0+y, v)
		}
	}
}

// inverseMCT undoes the reversible colour transform for the 5/3 path and the
// irreversible one for 9/7 (G.2, G.3). It couples three components sample for
// sample, so it needs all three on the same grid.
func inverseMCT[T sample](cs *codestream, t *tile, planes []*plane[T], tx0, ty0, tx1, ty1 int) error {
	reversible := cs.styleFor(t, 0).reversible
	p0, p1, p2 := planes[0], planes[1], planes[2]
	for _, c := range cs.comps[:3] {
		if c.dx != cs.comps[0].dx || c.dy != cs.comps[0].dy {
			return errors.New("jpeg2000: the component transform is on but the components are sampled differently")
		}
	}
	for y := max(ty0, p0.y0); y < min(ty1, p0.y1); y++ {
		for x := max(tx0, p0.x0); x < min(tx1, p0.x1); x++ {
			y0, u, v := float64(*p0.at(x, y)), float64(*p1.at(x, y)), float64(*p2.at(x, y))
			if reversible {
				// RCT (G-6): the green component first, then red and blue
				// from the two chrominance differences.
				g := y0 - math.Floor((u+v)/4)
				*p0.at(x, y) = T(v + g) // R
				*p1.at(x, y) = T(g)     // G
				*p2.at(x, y) = T(u + g) // B
			} else {
				// ICT (G-9): the usual YCbCr inverse.
				*p0.at(x, y) = T(y0 + 1.402*v)
				*p1.at(x, y) = T(y0 - 0.344136*u - 0.714136*v)
				*p2.at(x, y) = T(y0 + 1.772*u)
			}
		}
	}
	return nil
}

// The colour components are always the first, in order — one or three — so all
// that is left is which of the two, whether three are sYCC, and where opacity
// is.
type channels struct {
	grey          bool
	ycc           bool // the colour components are sYCC, to come back as RGB
	alpha         int  // component carrying opacity, -1 when the image is opaque
	premultiplied bool // the colour components are multiplied by it
}

// straight reports whether the picture has an opacity the colour is not
// multiplied by, which the image package keeps in its NRGBA types.
func (ch channels) straight() bool { return ch.alpha >= 0 && !ch.premultiplied }

func (ch channels) rgb() (r, g, b int) { //nolint:unparam // red is always the first component; the three are named together
	if ch.grey {
		return 0, 0, 0
	}
	return 0, 1, 2
}

func (ch channels) colours() int {
	if ch.grey {
		return 1
	}
	return 3
}

// Components deeper than eight bits keep their precision.
func (ch channels) model(deep bool) color.Model {
	switch {
	case ch.straight() && deep:
		return color.NRGBA64Model
	case ch.straight():
		return color.NRGBAModel
	case ch.grey && ch.alpha < 0 && deep:
		return color.Gray16Model
	case ch.grey && ch.alpha < 0:
		return color.GrayModel
	case deep:
		return color.RGBA64Model
	default:
		return color.RGBAModel
	}
}

// An encoder that writes no channel definition box still conventionally puts
// opacity last. Colour sampled 4:2:0 or 4:2:2 is taken to be sYCC when nothing
// names a colourspace, as opj_decompress takes it.
func (c *container) layout(comps []component) channels {
	n := len(comps)
	ch := channels{alpha: -1, grey: n < 3 || (c.haveColour && c.greyscale)}
	ch.ycc = !ch.grey && (c.ycc || !c.haveColour && chromaSubsampled(comps))
	switch {
	case c.haveCdef:
		if c.alpha >= 0 && c.alpha < n {
			ch.alpha, ch.premultiplied = c.alpha, c.premultiplied
		}
	case n > ch.colours():
		ch.alpha = ch.colours()
	}
	return ch
}

// chromaSubsampled is opj_decompress's guess at sYCC: three components, the
// second and third at half the first's width, and at its height or half of it.
// OpenJPEG guesses at other samplings too, but converts none of them.
func chromaSubsampled(comps []component) bool {
	if len(comps) != 3 {
		return false
	}
	y, cb, cr := comps[0], comps[1], comps[2]
	return y.dx == 1 && y.dy == 1 && cb.dx == 2 && cr.dx == 2 && cb.dy == cr.dy && (cb.dy == 1 || cb.dy == 2)
}

// pixelBytes is what toImage allocates a pixel.
func (ch channels) pixelBytes(deep bool) int64 {
	n := int64(4)
	if ch.grey && ch.alpha < 0 {
		n = 1
	}
	if deep {
		n *= 2
	}
	return n
}

// A component of more than eight bits makes the picture keep sixteen.
func deepComponents(cs *codestream) bool {
	for _, c := range cs.comps {
		if c.depth > 8 {
			return true
		}
	}
	return false
}

func toImage[T sample](cs *codestream, planes []*plane[T], ch channels) (image.Image, error) {
	w, h := cs.x1-cs.x0, cs.y1-cs.y0
	if w <= 0 || h <= 0 {
		return nil, errors.New("jpeg2000: empty image")
	}

	level := func(c, x, y int) float64 {
		comp := cs.comps[c]
		p := planes[c]
		// Subsampled components repeat their samples over the grid. A component's
		// first sample is at ceil(x0/dx), so from an odd origin the image's first
		// column or row falls before it, and takes it.
		px := min(max((cs.x0+x)/comp.dx, p.x0), p.x1-1)
		py := min(max((cs.y0+y)/comp.dy, p.y0), p.y1-1)
		// Undo the DC level shift of G.1. A signed component never had one, but the same
		// offset is what makes it viewable.
		return float64(*p.at(px, py)) + math.Ldexp(1, comp.depth-1)
	}
	full := func(c int) float64 { return float64(uint64(1)<<cs.comps[c].depth - 1) }
	// Every component is normalised to the full 16-bit range.
	scale := func(c int, v float64) float64 {
		switch {
		case v <= 0:
			return 0
		case v >= full(c):
			return 0xFFFF
		default:
			return v * 0xFFFF / full(c)
		}
	}
	sample := func(c, x, y int) float64 { return scale(c, level(c, x, y)) }
	// sYCC comes back as RGB by the inverse of BT.601 at full range, the chroma
	// centred on its DC level, from samples first rounded into their component's
	// range. The coefficients and the truncation are those of OpenJPEG's
	// sycc_to_rgb, so as to agree with opj_decompress to the level, and the result
	// is on the luma's scale.
	whole := func(c, x, y int) float64 { return min(max(math.RoundToEven(level(c, x, y)), 0), full(c)) }
	ycc := func(x, y int) [3]float64 {
		lum := whole(0, x, y)
		cb := whole(1, x, y) - math.Ldexp(1, cs.comps[1].depth-1)
		cr := whole(2, x, y) - math.Ldexp(1, cs.comps[2].depth-1)
		// Each product is rounded before the sum, as OpenJPEG's C rounds it: the
		// conversions keep Go from fusing the two into one multiply-add, which
		// arm64 offers and which lands on the other side of a truncation.
		return [3]float64{
			scale(0, lum+math.Trunc(1.402*cr)),
			scale(0, lum-math.Trunc(float64(0.344*cb)+float64(0.714*cr))),
			scale(0, lum+math.Trunc(1.772*cb)),
		}
	}
	r, g, b := ch.rgb()
	deep := deepComponents(cs)
	rect := image.Rect(0, 0, w, h)

	// The six picture types the image package offers come down to two layouts — one
	// sample a pixel or four — in one of two widths. Opacity is written as the
	// codestream has it, premultiplied into the colour or not.
	width := 1
	if deep {
		width = 2
	}
	put := func(pix []uint8, off int, v float64) {
		if !deep {
			pix[off] = uint8(v/0x101 + 0.5)
			return
		}
		s := uint16(v + 0.5)
		pix[off], pix[off+1] = uint8(s>>8), uint8(s)
	}

	if ch.grey && ch.alpha < 0 {
		pix := make([]uint8, w*h*width)
		for y := range h {
			for x := range w {
				put(pix, (y*w+x)*width, sample(r, x, y))
			}
		}
		if deep {
			return &image.Gray16{Pix: pix, Stride: w * 2, Rect: rect}, nil
		}
		return &image.Gray{Pix: pix, Stride: w, Rect: rect}, nil
	}

	stride := w * 4 * width
	pix := make([]uint8, h*stride)
	for y := range h {
		for x := range w {
			i := y*stride + x*4*width
			alpha := float64(0xFFFF)
			if ch.alpha >= 0 {
				alpha = sample(ch.alpha, x, y)
			}
			var colour [3]float64
			if ch.ycc {
				colour = ycc(x, y)
			} else {
				colour = [3]float64{sample(r, x, y), sample(g, x, y), sample(b, x, y)}
			}
			for k, v := range colour {
				// A premultiplied colour cannot exceed its opacity, though a lossy
				// codestream can say it does.
				if ch.premultiplied {
					v = min(v, alpha)
				}
				put(pix, i+k*width, v)
			}
			put(pix, i+3*width, alpha)
		}
	}
	switch {
	case ch.straight() && deep:
		return &image.NRGBA64{Pix: pix, Stride: stride, Rect: rect}, nil
	case ch.straight():
		return &image.NRGBA{Pix: pix, Stride: stride, Rect: rect}, nil
	case deep:
		return &image.RGBA64{Pix: pix, Stride: stride, Rect: rect}, nil
	default:
		return &image.RGBA{Pix: pix, Stride: stride, Rect: rect}, nil
	}
}
