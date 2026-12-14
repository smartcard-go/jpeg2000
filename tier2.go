package jpeg2000

import (
	"cmp"
	"errors"
	"fmt"
	"iter"
	"math/bits"
	"slices"
)

// Tier-2: the packet headers of ISO/IEC 15444-1 annex B. A packet carries one
// layer of one resolution of one component of one precinct; its header says
// which code-blocks contribute, how many coding passes each contributes and how
// many bytes those passes occupy.

// A packet header is packed MSB-first with the bit-stuffing rule that a 0xFF
// byte is followed by a 7-bit byte (B.10.1).
type bitReader struct {
	data []byte
	pos  int
	bits uint32
	n    uint
	prev byte
}

func (r *bitReader) bit() int {
	if r.n == 0 {
		if r.pos >= len(r.data) {
			// Running past the end yields zeros; a malformed packet is caught by the length
			// checks.
			return 0
		}
		b := r.data[r.pos]
		r.pos++
		if r.prev == 0xFF {
			// After 0xFF only seven bits are carried.
			r.bits, r.n = uint32(b&0x7F), 7
		} else {
			r.bits, r.n = uint32(b), 8
		}
		r.prev = b
	}
	r.n--
	return int(r.bits>>r.n) & 1
}

func (r *bitReader) read(n int) int { return int(r.readWide(n)) }

// readWide is read for the one field wide enough — 39 bits — to overflow an int
// where an int is 32 bits.
func (r *bitReader) readWide(n int) uint64 {
	var v uint64
	for range n {
		v = v<<1 | uint64(r.bit())
	}
	return v
}

// align discards the partial byte, and a header whose last byte is 0xFF carries
// one more stuffed byte belonging to it rather than to the packet body — whether
// or not that 0xFF was fully consumed.
func (r *bitReader) align() {
	if r.prev == 0xFF {
		r.pos++
	}
	r.n = 0
	r.prev = 0
}

// tagTree is the hierarchical tree of B.10.2, used for code-block inclusion and
// for the count of leading zero bit-planes.
type tagTree struct {
	w, h   int
	levels int
	value  [][]int  // per level, the partial value
	known  [][]bool // per level, whether the value is final
	dims   [][2]int
}

func newTagTree(w, h int) *tagTree {
	t := &tagTree{w: w, h: h}
	for lw, lh := w, h; ; lw, lh = ceilDiv(lw, 2), ceilDiv(lh, 2) {
		t.dims = append(t.dims, [2]int{lw, lh})
		t.value = append(t.value, make([]int, lw*lh))
		t.known = append(t.known, make([]bool, lw*lh))
		if lw <= 1 && lh <= 1 {
			break
		}
	}
	t.levels = len(t.dims)
	return t
}

// decode reads bits until the leaf's value is known or is shown to exceed
// threshold, and reports whether it is final.
func (t *tagTree) decode(r *bitReader, x, y, threshold int) (int, bool) {
	lower := 0
	for level := t.levels - 1; level >= 0; level-- {
		lx, ly := x>>uint(level), y>>uint(level)
		i := ly*t.dims[level][0] + lx
		if t.value[level][i] < lower {
			t.value[level][i] = lower
		}
		for !t.known[level][i] && t.value[level][i] < threshold {
			if r.bit() == 1 {
				t.known[level][i] = true
			} else {
				t.value[level][i]++
			}
		}
		lower = t.value[level][i]
		if !t.known[level][i] {
			// The value is at least the threshold; nothing below can be known.
			return lower, false
		}
	}
	return lower, true
}

type codeblock struct {
	x0, y0, x1, y1 int // in subband coordinates
	included       bool
	zeroPlanes     int
	lblock         int
	passes         int
	data           []byte
	ends           []int // where in data each terminated codeword segment ends
}

// precinct holds the code-blocks of one subband within one precinct, and the two
// tag trees the packet headers index them by.
type precinct struct {
	blocks    []codeblock
	w, h      int
	inclusion *tagTree
	zeroBits  *tagTree
	layers    int // whose packets have been read, counted in the resolution's first subband

	// The encoder's side of the same two trees, built when it knows every
	// code-block's inclusion and zero bit-plane count.
	inclusionEnc *tagTreeEncoder
	zeroBitsEnc  *tagTreeEncoder
}

type band struct {
	kind           bandKind
	x0, y0, x1, y1 int // subband coordinates
	nb             int // decomposition level of the band
	quantIdx       int // index into the quantization tables
	precincts      []precinct
	coeff          []float64 // the encoder's coefficients, (x1-x0) * (y1-y0)
}

func (b *band) width() int { return b.x1 - b.x0 }

type resolution struct {
	level          int // r
	x0, y0, x1, y1 int // resolution coordinates
	bands          []band
	npx, npy       int // precinct counts
	ppx, ppy       uint
}

type tileComponent struct {
	x0, y0, x1, y1 int
	res            []resolution
	style          *codingStyle
	quant          *quantization
	roiShift       int
}

func (tc *tileComponent) bands() iter.Seq[*band] {
	return func(yield func(*band) bool) {
		for r := range tc.res {
			for bi := range tc.res[r].bands {
				if !yield(&tc.res[r].bands[bi]) {
					return
				}
			}
		}
	}
}

// hasData reports whether any packet gave the tile-component's code-blocks data.
func (tc *tileComponent) hasData() bool {
	for b := range tc.bands() {
		for blk := range b.codeblocks() {
			if blk.included && blk.passes > 0 {
				return true
			}
		}
	}
	return false
}

func (b *band) codeblocks() iter.Seq[*codeblock] {
	return func(yield func(*codeblock) bool) {
		for pi := range b.precincts {
			for k := range b.precincts[pi].blocks {
				if !yield(&b.precincts[pi].blocks[k]) {
					return
				}
			}
		}
	}
}

// buildTileComponent computes the geometry of B.5 to B.7: resolutions, subbands,
// precincts and code-blocks, each charged to the budget before it is allocated.
func buildTileComponent(cs *codestream, t *tile, c, tx0, ty0, tx1, ty1 int, bud *budget) (*tileComponent, error) {
	comp := cs.comps[c]
	style := cs.styleFor(t, c)
	tc := &tileComponent{
		x0:       ceilDiv(tx0, comp.dx),
		y0:       ceilDiv(ty0, comp.dy),
		x1:       ceilDiv(tx1, comp.dx),
		y1:       ceilDiv(ty1, comp.dy),
		style:    style,
		quant:    cs.quantFor(t, c),
		roiShift: cs.roiShift(t, c),
	}
	n := style.levels
	if err := bud.take(int64(n+1), sizeOf[resolution](), geometry); err != nil {
		return nil, err
	}
	tc.res = make([]resolution, n+1)

	for r := 0; r <= n; r++ {
		shift := uint(n - r)
		res := &tc.res[r]
		res.level = r
		res.x0, res.y0 = ceilDivPow2(tc.x0, shift), ceilDivPow2(tc.y0, shift)
		res.x1, res.y1 = ceilDivPow2(tc.x1, shift), ceilDivPow2(tc.y1, shift)
		res.ppx, res.ppy = style.precinctExp(r)

		// Precinct counts on the resolution grid (B-16).
		if res.x1 > res.x0 {
			res.npx = ceilDivPow2(res.x1, res.ppx) - res.x0>>res.ppx
		}
		if res.y1 > res.y0 {
			res.npy = ceilDivPow2(res.y1, res.ppy) - res.y0>>res.ppy
		}
		if res.npy > 0 && res.npx > maxPrecincts/res.npy {
			return nil, fmt.Errorf("%w: %d by %d precincts at one resolution",
				ErrUnsupported, res.npx, res.npy)
		}

		// The code-block size inside a precinct is capped by the precinct size, and for
		// r > 0 the precinct halves when projected into the subbands (B.7).
		cbx, cby := style.xcb, style.ycb
		pbx, pby := res.ppx, res.ppy
		if r > 0 {
			if pbx > 0 {
				pbx--
			}
			if pby > 0 {
				pby--
			}
		}
		cbx, cby = min(cbx, pbx), min(cby, pby)

		kinds := []bandKind{bandLL}
		if r > 0 {
			kinds = []bandKind{bandHL, bandLH, bandHH}
		}
		if err := bud.take(int64(len(kinds)), sizeOf[band](), geometry); err != nil {
			return nil, err
		}
		for _, kind := range kinds {
			b := band{kind: kind}
			nb := n - r + 1
			if r == 0 {
				nb = n
			}
			b.nb = nb
			// The band's offset within the resolution it splits off (B-15).
			var xob, yob int
			switch kind {
			case bandLL: // no offset: the LL band shares the tile's origin
			case bandHL:
				xob = 1
			case bandLH:
				yob = 1
			case bandHH:
				xob, yob = 1, 1
			}
			b.x0 = bandCoord(tc.x0, nb, xob)
			b.x1 = bandCoord(tc.x1, nb, xob)
			b.y0 = bandCoord(tc.y0, nb, yob)
			b.y1 = bandCoord(tc.y1, nb, yob)
			b.quantIdx = quantIndex(r, kind)
			if err := buildPrecincts(&b, res, cbx, cby, pbx, pby, bud); err != nil {
				return nil, err
			}
			res.bands = append(res.bands, b)
		}
	}
	return tc, nil
}

// bandCoord is equation B-15: a tile-component edge projected into a subband.
// It works in 64 bits, since the band's offset at 32 levels is 2^31.
func bandCoord(t, nb, ob int) int {
	num := int64(t)
	if ob != 0 {
		num -= 1 << (nb - 1)
	}
	den := uint(nb)
	// Arithmetic ceiling for a value that can be negative when the tile origin is
	// offset.
	if num >= 0 {
		return int((num + 1<<den - 1) >> den)
	}
	return int(-((-num) >> den))
}

// quantIndex is the position of a subband's step size in the QCD/QCC list: the
// LL band first, then three per resolution level.
func quantIndex(r int, kind bandKind) int {
	if r == 0 {
		return 0
	}
	return 3*(r-1) + int(kind)
}

// maxPrecincts bounds the partition a header may ask for, whatever the budget:
// precinct and code-block grids cost time to build as well as memory.
const maxPrecincts = 1 << 20

// geometry is what the budget's refusal names when the geometry outgrows it.
const geometry = "the precincts and code-blocks of a tile"

// treeBytes is about what newTagTree(w, h) allocates: the leaves and fewer
// nodes than that above them, each an int and a bool, and three slice headers a
// level.
func treeBytes(w, h int) int64 {
	levels := int64(bits.Len(uint(max(w, h)-1)) + 1)
	return sizeOf[tagTree]() + levels*(2*sizeOf[[]int]()+sizeOf[[2]int]()) +
		2*int64(w)*int64(h)*(sizeOf[int]()+sizeOf[bool]())
}

func buildPrecincts(b *band, res *resolution, cbx, cby, pbx, pby uint, bud *budget) error {
	n := res.npx * res.npy
	if n == 0 {
		return nil
	}
	// A position-driven progression order also places each precinct (walkPackets).
	if err := bud.take(int64(n), sizeOf[precinct]()+sizeOf[placedPrecinct](), geometry); err != nil {
		return err
	}
	b.precincts = make([]precinct, n)
	// The precinct grid in subband coordinates: for r > 0 the resolution grid halves
	// into the subbands, which the reduced pbx/pby already account for.
	for py := range res.npy {
		for px := range res.npx {
			p := &b.precincts[py*res.npx+px]
			// Precinct bounds in subband coordinates, anchored at the origin.
			sx0, sy0 := res.x0>>res.ppx, res.y0>>res.ppy
			px0 := (sx0 + px) << pbx
			py0 := (sy0 + py) << pby
			px1 := int(min(int64(px0)+1<<pbx, int64(b.x1)))
			py1 := int(min(int64(py0)+1<<pby, int64(b.y1)))
			px0, py0 = max(px0, b.x0), max(py0, b.y0)
			if px1 <= px0 || py1 <= py0 {
				p.w, p.h = 0, 0
				if err := bud.take(2, treeBytes(1, 1), geometry); err != nil {
					return err
				}
				p.inclusion, p.zeroBits = newTagTree(1, 1), newTagTree(1, 1)
				continue
			}
			// Code-blocks partition the subband from the origin.
			cx0, cy0 := px0>>cbx, py0>>cby
			cx1, cy1 := ceilDivPow2(px1, cbx), ceilDivPow2(py1, cby)
			p.w, p.h = cx1-cx0, cy1-cy0
			if p.w <= 0 || p.h <= 0 {
				return errors.New("jpeg2000: empty code-block grid")
			}
			if p.w > maxPrecincts/p.h {
				return fmt.Errorf("%w: %d by %d code-blocks in one precinct",
					ErrUnsupported, p.w, p.h)
			}
			if err := bud.take(1, int64(p.w*p.h)*sizeOf[codeblock]()+2*treeBytes(p.w, p.h), geometry); err != nil {
				return err
			}
			p.blocks = make([]codeblock, p.w*p.h)
			for cy := cy0; cy < cy1; cy++ {
				for cx := cx0; cx < cx1; cx++ {
					blk := &p.blocks[(cy-cy0)*p.w+(cx-cx0)]
					blk.x0, blk.y0 = max(cx<<cbx, px0), max(cy<<cby, py0)
					blk.x1, blk.y1 = min((cx+1)<<cbx, px1), min((cy+1)<<cby, py1)
					blk.lblock = 3
				}
			}
			p.inclusion, p.zeroBits = newTagTree(p.w, p.h), newTagTree(p.w, p.h)
		}
	}
	return nil
}

type packetBlock struct {
	p    *precinct
	blk  *codeblock
	x, y int
}

// packetBlocks yields the code-blocks one packet covers in the order its header
// names them (B.10): every subband of the resolution in turn, and within each
// the precinct's blocks in raster order. Both directions walk it.
func (res *resolution) packetBlocks(precIdx int) iter.Seq[packetBlock] {
	return func(yield func(packetBlock) bool) {
		for bi := range res.bands {
			b := &res.bands[bi]
			if precIdx >= len(b.precincts) {
				continue
			}
			p := &b.precincts[precIdx]
			for i := range p.blocks {
				blk := &p.blocks[i]
				if blk.x1 <= blk.x0 || blk.y1 <= blk.y0 {
					continue
				}
				if !yield(packetBlock{p: p, blk: blk, x: i % p.w, y: i / p.w}) {
					return
				}
			}
		}
	}
}

// blockVisitsPerByte bounds the code-blocks a tile's packet headers may name
// against the bytes they occupy: reading a packet walks its whole precinct
// whether or not the packet says anything about it, and a packet that says
// nothing costs one byte. The corpus stays under one visit per byte.
const blockVisitsPerByte = 64

type packetReader struct {
	data   []byte
	pos    int
	style  *codingStyle
	visits int64 // code-blocks the headers may still name
	bud    *budget
}

func (pr *packetReader) readPacket(res *resolution, precIdx, layer int, cbStyle uint8) error {
	// An optional SOP marker precedes the packet.
	if pr.style.sop && pr.pos+1 < len(pr.data) &&
		pr.data[pr.pos] == 0xFF && pr.data[pr.pos+1] == 0x91 {
		pr.pos += 6
	}
	r := &bitReader{data: pr.data, pos: pr.pos}

	// A code-block's contribution comes in one piece per codeword segment it
	// adds to, each with a length of its own (B.10.7.2).
	type contribution struct {
		blk    *codeblock
		passes int
		length int
		ends   bool // its last pass ends the segment
	}
	var contribs []contribution

	if r.bit() == 1 { // non-empty packet
		for pb := range res.packetBlocks(precIdx) {
			pr.visits--
			if pr.visits < 0 {
				return fmt.Errorf("jpeg2000: packet headers name more code-blocks than %d bytes of tile data can describe",
					len(pr.data))
			}
			blk := pb.blk
			var included bool
			if blk.included {
				included = r.bit() == 1
			} else {
				v, known := pb.p.inclusion.decode(r, pb.x, pb.y, layer+1)
				included = known && v <= layer
			}
			if !included {
				continue
			}
			if !blk.included {
				// The zero bit-planes are read once, when the block first contributes.
				for t := 1; ; t++ {
					v, known := pb.p.zeroBits.decode(r, pb.x, pb.y, t)
					if known {
						blk.zeroPlanes = v
						break
					}
					if t > 74 {
						return errors.New("jpeg2000: zero bit-plane count runs away")
					}
				}
				blk.included = true
			}
			passes := readPassCount(r)
			// Lblock grows by the number of 1 bits that precede the 0.
			for r.bit() == 1 {
				blk.lblock++
				if blk.lblock > 32 {
					return errors.New("jpeg2000: code-block length exponent runs away")
				}
			}
			// The passes are split where a segment ends, and each piece's length is
			// Lblock + floor(log2(its passes)) bits. A length past the end of the packet
			// data means a truncated stream however far past it is, so capping it there
			// keeps the check below sound on a 32-bit int.
			for first, end := blk.passes, blk.passes+passes; first < end; {
				n := 1
				for first+n < end && !terminates(cbStyle, first+n-1) {
					n++
				}
				length := min(r.readWide(blk.lblock+intLog2(n)), uint64(len(pr.data))+1)
				contribs = append(contribs, contribution{
					blk: blk, passes: n, length: int(length),
					ends: terminates(cbStyle, first+n-1),
				})
				first += n
			}
		}
	}
	r.align()
	// Aligning can step past the end of a truncated packet, and so can the
	// end-of-packet marker skip below.
	pr.pos = min(r.pos, len(pr.data))
	if pr.style.eph {
		if pr.pos+1 < len(pr.data) && pr.data[pr.pos] == 0xFF && pr.data[pr.pos+1] == 0x92 {
			pr.pos += 2
		}
	}
	for _, c := range contribs {
		// A truncated packet gives the block what is left, and stops.
		n := min(c.length, len(pr.data)-pr.pos)
		c.blk.data = append(c.blk.data, pr.data[pr.pos:pr.pos+n]...)
		if c.ends {
			// A header can end a segment every three bits, so what it costs is
			// charged: unchecked it would come to many times the file.
			if err := pr.bud.take(1, sizeOf[int](), "the codeword segments of a tile"); err != nil {
				return err
			}
			c.blk.ends = append(c.blk.ends, len(c.blk.data))
		}
		c.blk.passes += c.passes
		pr.pos += n
		if n < c.length {
			return errNoPacketsLeft
		}
	}
	return nil
}

// readPassCount decodes the number of coding passes a code-block contributes
// (table B.4).
func readPassCount(r *bitReader) int {
	if r.bit() == 0 {
		return 1
	}
	if r.bit() == 0 {
		return 2
	}
	if v := r.read(2); v < 3 {
		return 3 + v
	}
	if v := r.read(5); v < 31 {
		return 6 + v
	}
	return 37 + r.read(7)
}

// intLog2 is floor(log2(n)) for n >= 1, the number of extra length bits a
// multi-pass contribution needs.
func intLog2(n int) int {
	if n <= 1 {
		return 0
	}
	return bits.Len(uint(n)) - 1
}

// A header may name far more layers and precincts than the bitstream carries — a
// truncated file always does.
var errNoPacketsLeft = errors.New("jpeg2000: no packets left")

func decodePackets(cs *codestream, t *tile, comps []*tileComponent, bud *budget) error {
	err := walkPackets(cs, t, comps, bud)
	if errors.Is(err, errNoPacketsLeft) {
		return nil
	}
	return err
}

// walkPackets reads a tile's packets in its progression order, or the order of
// each of its progression order changes in turn. A nil tile-component, one with
// no samples in the tile, has none.
func walkPackets(cs *codestream, t *tile, comps []*tileComponent, bud *budget) error {
	style := cs.styleFor(t, 0)
	pr := &packetReader{data: t.data, style: style, visits: blockVisitsPerByte * int64(len(t.data)), bud: bud}

	// Only the resolutions with precincts have packets. The walk takes in no
	// others, or a header could name 65535 layers of 32 levels of thousands of
	// components for a tile with nothing in it, and every step would cost time
	// with no data to pay for it; as it is each step reads a packet, at least a
	// byte. withPrecincts[r] lists the components that have them at resolution r.
	var withPrecincts [][]int
	for c, tc := range comps {
		if tc == nil {
			continue
		}
		for r := range tc.res {
			if precinctCount(tc, r) == 0 {
				continue
			}
			for len(withPrecincts) <= r {
				withPrecincts = append(withPrecincts, nil)
			}
			withPrecincts[r] = append(withPrecincts[r], c)
		}
	}
	if len(withPrecincts) == 0 {
		return nil
	}

	// A packet an earlier progression has sent is passed over, a step that reads
	// nothing, which is why a tile's progressions are bounded. The layers whose
	// packets a precinct has had are always its first few, since every
	// progression takes them in order from the first.
	emit := func(l, r, c, p int) error {
		res := &comps[c].res[r]
		prec := &res.bands[0].precincts[p]
		if l < prec.layers {
			return nil
		}
		if pr.pos >= len(pr.data) {
			return errNoPacketsLeft
		}
		prec.layers++
		return pr.readPacket(res, p, l, comps[c].style.cbStyle)
	}

	// Without progression order changes, the coding style's order runs over
	// everything.
	changes := cs.progressionChanges(t)
	if len(changes) == 0 {
		changes = []progressionChange{{r1: len(withPrecincts), c1: len(comps), layers: style.layers, order: style.progression}}
	}
	var placed []placedPrecinct
	for _, pc := range changes {
		layers, r1 := min(pc.layers, style.layers), min(pc.r1, len(withPrecincts))
		within := func(c int) bool { return pc.c0 <= c && c < pc.c1 }
		// One layer of one resolution, component by component.
		layerOf := func(l, r int) error {
			for _, c := range withPrecincts[r] {
				if !within(c) {
					continue
				}
				for p := range precinctCount(comps[c], r) {
					if err := emit(l, r, c, p); err != nil {
						return err
					}
				}
			}
			return nil
		}
		switch pc.order {
		case progLRCP:
			for l := range layers {
				for r := pc.r0; r < r1; r++ {
					if err := layerOf(l, r); err != nil {
						return err
					}
				}
			}
		case progRLCP:
			for r := pc.r0; r < r1; r++ {
				for l := range layers {
					if err := layerOf(l, r); err != nil {
						return err
					}
				}
			}
		default:
			// The other three walk the tile's reference grid, and a precinct's packets
			// come where the walk reaches it (B.12.1.3 to B.12.1.5).
			if placed == nil {
				placed = placePrecincts(cs, t, comps)
			}
			slices.SortFunc(placed, positionOrder(pc.order))
			for _, pp := range placed {
				if pp.r < pc.r0 || pp.r >= r1 || !within(pp.c) {
					continue
				}
				for l := range layers {
					if err := emit(l, pp.r, pp.c, pp.p); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func precinctCount(tc *tileComponent, r int) int {
	if r >= len(tc.res) {
		return 0
	}
	return tc.res[r].npx * tc.res[r].npy
}

// placedPrecinct is a precinct with the point of the tile's reference grid where
// the position-driven orders reach it.
type placedPrecinct struct {
	y, x    int64
	r, c, p int
}

// placePrecincts finds where the walk of B.12.1.3 meets each precinct: at the
// multiple of the precinct's size on the reference grid where it begins, or at
// the tile's edge for a first precinct that begins before the tile does.
func placePrecincts(cs *codestream, t *tile, comps []*tileComponent) []placedPrecinct {
	tx0, ty0, _, _ := cs.tileBounds(t.index)
	var placed []placedPrecinct
	for c, tc := range comps {
		if tc == nil {
			continue
		}
		for r := range tc.res {
			res := &tc.res[r]
			// A sample of this resolution spans 2^(NL-r) of the component's, and each of
			// those XRsiz by YRsiz points of the reference grid.
			levels := uint(len(tc.res) - 1 - r)
			sx, sy := int64(cs.comps[c].dx)<<levels, int64(cs.comps[c].dy)<<levels
			for j := range res.npy {
				y := precinctEdge(ty0, res.y0, res.ppy, sy, j)
				for i := range res.npx {
					x := precinctEdge(tx0, res.x0, res.ppx, sx, i)
					placed = append(placed, placedPrecinct{y: y, x: x, r: r, c: c, p: j*res.npx + i})
				}
			}
		}
	}
	return placed
}

// precinctEdge places the i'th precinct along one axis of a resolution that
// starts at r0, with precincts 2^pp samples wide and samples spacing points of
// the reference grid apart. Unless r0 is itself on a precinct boundary the first
// precinct begins before the tile, and the walk meets it at the tile's edge t0.
func precinctEdge(t0, r0 int, pp uint, spacing int64, i int) int64 {
	if i == 0 && r0&(1<<pp-1) != 0 {
		return int64(t0)
	}
	return int64(r0>>pp+i) * spacing << pp
}

// positionOrder nests the walk as the progression order says — resolution
// outermost in RPCL, position in PCRL, component in CPRL — with layers innermost
// in all three.
func positionOrder(progression int) func(a, b placedPrecinct) int {
	switch progression {
	case progRPCL:
		return func(a, b placedPrecinct) int {
			return cmp.Or(cmp.Compare(a.r, b.r), cmp.Compare(a.y, b.y), cmp.Compare(a.x, b.x), cmp.Compare(a.c, b.c))
		}
	case progPCRL:
		return func(a, b placedPrecinct) int {
			return cmp.Or(cmp.Compare(a.y, b.y), cmp.Compare(a.x, b.x), cmp.Compare(a.c, b.c), cmp.Compare(a.r, b.r))
		}
	default: // progCPRL
		return func(a, b placedPrecinct) int {
			return cmp.Or(cmp.Compare(a.c, b.c), cmp.Compare(a.y, b.y), cmp.Compare(a.x, b.x), cmp.Compare(a.r, b.r))
		}
	}
}

// The encoder half of annex B: the packet header is written by walking the same
// bands, precincts and code-blocks the reader walks.

// bitWriter packs MSB-first, under the bit-stuffing rule that a 0xFF byte is
// followed by a seven-bit one (B.10.1).
type bitWriter struct {
	out  []byte
	acc  uint32
	n    uint
	prev byte
}

func (w *bitWriter) capacity() uint {
	if w.prev == 0xFF {
		return 7
	}
	return 8
}

func (w *bitWriter) bit(b int) {
	w.acc = w.acc<<1 | uint32(b&1)
	w.n++
	if w.n == w.capacity() {
		w.emit(byte(w.acc))
	}
}

func (w *bitWriter) write(v, n int) {
	for i := n - 1; i >= 0; i-- {
		w.bit(v >> uint(i) & 1)
	}
}

func (w *bitWriter) emit(b byte) {
	w.out = append(w.out, b)
	w.prev, w.acc, w.n = b, 0, 0
}

// align pads the partial byte with zeros, and a header ending on 0xFF carries
// one more stuffed byte, which the reader's align skips.
func (w *bitWriter) align() {
	if w.n > 0 {
		w.emit(byte(w.acc << (w.capacity() - w.n)))
	}
	if w.prev == 0xFF {
		w.emit(0)
	}
	w.prev, w.acc, w.n = 0, 0, 0
}

// tagTreeEncoder carries the true value of every node alongside the partial
// value it has signalled, which is the decoder's state kept in step.
type tagTreeEncoder struct {
	*tagTree

	node [][]int // the true value at each node: the minimum below it
}

func newTagTreeEncoder(w, h int) *tagTreeEncoder {
	t := &tagTreeEncoder{tagTree: newTagTree(w, h)}
	for _, d := range t.dims {
		t.node = append(t.node, make([]int, d[0]*d[1]))
	}
	return t
}

func (t *tagTreeEncoder) set(x, y, v int) { t.node[0][y*t.dims[0][0]+x] = v }

// build propagates each node's value up as the minimum of its children: a
// threshold ruled out at a node rules it out for everything below.
func (t *tagTreeEncoder) build() {
	for level := 1; level < t.levels; level++ {
		w, h := t.dims[level][0], t.dims[level][1]
		below, bw, bh := t.node[level-1], t.dims[level-1][0], t.dims[level-1][1]
		for y := range h {
			for x := range w {
				best := -1
				for dy := range 2 {
					for dx := range 2 {
						cx, cy := 2*x+dx, 2*y+dy
						if cx >= bw || cy >= bh {
							continue
						}
						if v := below[cy*bw+cx]; best < 0 || v < best {
							best = v
						}
					}
				}
				t.node[level][y*w+x] = max(best, 0)
			}
		}
	}
}

func (t *tagTreeEncoder) encode(w *bitWriter, x, y, threshold int) {
	lower := 0
	for level := t.levels - 1; level >= 0; level-- {
		lx, ly := x>>uint(level), y>>uint(level)
		i := ly*t.dims[level][0] + lx
		if t.value[level][i] < lower {
			t.value[level][i] = lower
		}
		for !t.known[level][i] && t.value[level][i] < threshold {
			if t.value[level][i] < t.node[level][i] {
				w.bit(0)
				t.value[level][i]++
			} else {
				w.bit(1)
				t.known[level][i] = true
			}
		}
		lower = t.value[level][i]
		if !t.known[level][i] {
			return
		}
	}
}

// writePacket emits the header of B.10 and the contributions it describes.
// Everything this encoder writes is one layer, so a code-block either
// contributes all of its passes here or is left out.
func writePacket(out []byte, res *resolution, precIdx int) ([]byte, error) {
	var contribs []*codeblock
	for pb := range res.packetBlocks(precIdx) {
		if pb.blk.passes > 0 {
			contribs = append(contribs, pb.blk)
		}
	}

	w := &bitWriter{}
	if len(contribs) == 0 {
		// An empty packet is a single zero bit.
		w.bit(0)
		w.align()
		return append(out, w.out...), nil
	}
	w.bit(1)

	for pb := range res.packetBlocks(precIdx) {
		blk, p := pb.blk, pb.p
		// The inclusion tree answers either way: for a block that contributes it
		// resolves to this layer, and for one that does not it shows the first layer
		// past the threshold.
		p.inclusionEnc.encode(w, pb.x, pb.y, 1)
		if blk.passes == 0 {
			continue
		}
		// The zero bit-plane count is signalled once, and in full.
		for t := 1; !p.zeroBitsEnc.known[0][pb.y*p.w+pb.x]; t++ {
			p.zeroBitsEnc.encode(w, pb.x, pb.y, t)
			if t > 74 {
				return nil, errors.New("jpeg2000: zero bit-plane count runs away")
			}
		}
		writePassCount(w, blk.passes)
		// The length field is Lblock + floor(log2(passes)) bits wide, and Lblock grows
		// by one for each 1 bit written before the closing 0.
		need := bits32(uint32(len(blk.data)))
		for blk.lblock+intLog2(blk.passes) < need {
			w.bit(1)
			blk.lblock++
		}
		w.bit(0)
		w.write(len(blk.data), blk.lblock+intLog2(blk.passes))
	}
	w.align()

	out = append(out, w.out...)
	for _, blk := range contribs {
		out = append(out, blk.data...)
	}
	return out, nil
}

// writePassCount is table B.4, the mirror of readPassCount.
func writePassCount(w *bitWriter, n int) {
	switch {
	case n == 1:
		w.bit(0)
	case n == 2:
		w.write(0b10, 2)
	case n <= 5:
		w.write(0b11, 2)
		w.write(n-3, 2)
	case n <= 36:
		w.write(0b1111, 4)
		w.write(n-6, 5)
	default:
		w.write(0b111111111, 9)
		w.write(n-37, 7)
	}
}

// writePackets emits in LRCP over a single layer, which is what this encoder writes.
func writePackets(out []byte, comps []*tileComponent) ([]byte, error) {
	maxRes := 0
	for _, tc := range comps {
		maxRes = max(maxRes, len(tc.res))
	}
	for r := range maxRes {
		for _, tc := range comps {
			if r >= len(tc.res) {
				continue
			}
			res := &tc.res[r]
			var err error
			for p := range res.npx * res.npy {
				if out, err = writePacket(out, res, p); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}
