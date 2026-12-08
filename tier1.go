package jpeg2000

import "iter"

// Tier-1: the EBCOT coefficient bit modelling of ISO/IEC 15444-1 annex D. A
// code-block is coded one bit-plane at a time, most significant first, and each
// bit-plane in three passes — significance propagation, magnitude refinement,
// cleanup — over stripes four rows high, scanned column by column.

// Code-block style bits from the COD/COC marker (table A.19).
const (
	styleLazy     = 0x01 // selective arithmetic coding bypass
	styleReset    = 0x02 // reset context probabilities on each pass
	styleTerminal = 0x04 // terminate on each coding pass
	styleVertical = 0x08 // vertically causal context
	stylePredict  = 0x10 // predictable termination
	styleSegment  = 0x20 // segmentation symbols
)

// A code-block opens on a cleanup pass, for the one plane with nothing above it
// to propagate from.
const (
	passSignificance = iota
	passRefinement
	passCleanup
)

// codingPasses yields the coding passes in order (D.2). Both directions walk it,
// so neither can drift from the schedule the other keeps.
func codingPasses(numbps int) iter.Seq2[int, int] {
	return func(yield func(plane, kind int) bool) {
		plane, kind := numbps-1, passCleanup
		for plane >= 0 {
			if !yield(plane, kind) {
				return
			}
			if kind == passCleanup {
				plane, kind = plane-1, passSignificance
			} else {
				kind++
			}
		}
	}
}

// passKind is the kind of a code-block's i'th coding pass, counted from its
// first cleanup pass.
func passKind(i int) int {
	if i == 0 {
		return passCleanup
	}
	return (i - 1) % 3
}

// bypassed reports whether pass i is raw rather than arithmetic coded: under the
// bypass style the first ten passes, the code-block's four most significant
// bit-planes, go through the MQ coder, and after them only the cleanup passes do
// (D.6, table D.9).
func bypassed(style uint8, i int) bool {
	return style&styleLazy != 0 && i >= 10 && passKind(i) != passCleanup
}

// terminates reports whether pass i ends a codeword segment: every pass does
// under the termination style, and under the bypass style the tenth and each
// later one that hands over between the raw and the arithmetic coder. Otherwise
// the passes run on into one segment (D.4.1, table D.9).
func terminates(style uint8, i int) bool {
	switch {
	case style&styleTerminal != 0:
		return true
	case style&styleLazy != 0:
		return i >= 9 && passKind(i) != passSignificance
	default:
		return false
	}
}

// Per-coefficient flags kept while decoding a code-block.
const (
	flagSignificant = 1 << 0
	flagVisited     = 1 << 1 // coded in this bit-plane's significance pass
	flagRefined     = 1 << 2 // has been through a magnitude refinement already
	flagNegative    = 1 << 3
)

// zcContext maps neighbour counts to a zero-coding context (table D.1): the
// LL/LH table, the same with horizontal and vertical exchanged for HL, and the
// diagonal count for HH.
func zcContext(band bandKind, h, v, d int) int {
	return ctxZC0 + zcLabel(band, h, v, d)
}

func zcLabel(band bandKind, h, v, d int) int {
	switch band {
	case bandLL, bandLH:
	case bandHL:
		h, v = v, h
	case bandHH:
		hv := h + v
		switch {
		case d >= 3:
			return 8
		case d == 2 && hv >= 1:
			return 7
		case d == 2:
			return 6
		case d == 1 && hv >= 2:
			return 5
		case d == 1 && hv == 1:
			return 4
		case d == 1:
			return 3
		case hv >= 2:
			return 2
		case hv == 1:
			return 1
		default:
			return 0
		}
	}
	switch {
	case h == 2:
		return 8
	case h == 1 && v >= 1:
		return 7
	case h == 1 && d >= 1:
		return 6
	case h == 1:
		return 5
	case v == 2:
		return 4
	case v == 1:
		return 3
	case d >= 2:
		return 2
	case d == 1:
		return 1
	default:
		return 0
	}
}

// scContext maps sign contributions to a context and the bit that flips the
// decoded sign (table D.3). Each contribution sums +1 for significant and
// positive, -1 for significant and negative, clamped to [-1, 1].
func scContext(h, v int) (ctx, xorBit int) {
	if h < 0 {
		// The table is symmetric: negating both contributions flips the sign.
		ctx, xorBit = scContext(-h, -v)
		return ctx, 1 - xorBit
	}
	switch {
	case h == 1 && v == 1:
		return ctxSC0 + 4, 0
	case h == 1 && v == 0:
		return ctxSC0 + 3, 0
	case h == 1 && v == -1:
		return ctxSC0 + 2, 0
	case h == 0 && v == 1:
		return ctxSC0 + 1, 0
	case h == 0 && v == 0:
		return ctxSC0, 0
	default: // h == 0, v == -1
		return ctxSC0 + 1, 1
	}
}

// block is the coefficient state both directions share: the same neighbourhoods
// select the same contexts whether the bits are being read or written. The
// buffers carry a one-coefficient border so neighbour lookups need no bounds
// checks.
type block struct {
	w, h   int
	stride int
	flags  []uint8  // (w+2) * (h+2), with a zero border
	mag    []uint32 // magnitudes, same geometry
	band   bandKind
	style  uint8
}

func newBlock(w, h int, kind bandKind, style uint8) *block {
	return &block{
		w: w, h: h, stride: w + 2,
		flags: make([]uint8, (w+2)*(h+2)),
		mag:   make([]uint32, (w+2)*(h+2)),
		band:  kind,
		style: style,
	}
}

type codeblockDecoder struct {
	*block
	mq     *mqDecoder
	raw    rawDecoder
	bypass bool // the pass under way is raw
}

func (c *block) index(x, y int) int { return (y+1)*c.stride + x + 1 }

// scan yields every coefficient in the order all three passes visit them (D.2).
func (c *block) scan() iter.Seq2[int, int] {
	return func(yield func(x, y int) bool) {
		for y0 := 0; y0 < c.h; y0 += 4 {
			for x := range c.w {
				for y := y0; y < min(y0+4, c.h); y++ {
					if !yield(x, y) {
						return
					}
				}
			}
		}
	}
}

// columns is what the cleanup pass walks: its run-length mode speaks for a whole
// column at once.
func (c *block) columns() iter.Seq2[int, int] {
	return func(yield func(x, y0 int) bool) {
		for y0 := 0; y0 < c.h; y0 += 4 {
			for x := range c.w {
				if !yield(x, y0) {
					return
				}
			}
		}
	}
}

// seesBelow reports whether a coefficient's contexts take in the row below it.
// With a vertically causal context the next stripe is treated as insignificant
// (D.7), for the sign as for the significance and refinement contexts.
func (c *block) seesBelow(y int) bool {
	return c.style&styleVertical == 0 || y != min(y|3, c.h-1)
}

func (c *block) neighbours(x, y int) (h, v, d int) {
	i := c.index(x, y)
	sig := func(o int) int { return int(c.flags[o] & flagSignificant) }
	h = sig(i-1) + sig(i+1)
	up, down := i-c.stride, i+c.stride
	if !c.seesBelow(y) {
		v = sig(up)
		d = sig(up-1) + sig(up+1)
		return h, v, d
	}
	v = sig(up) + sig(down)
	d = sig(up-1) + sig(up+1) + sig(down-1) + sig(down+1)
	return h, v, d
}

// +1 when the neighbour is significant and positive, -1 when significant and
// negative.
func (c *block) signContribution(i int) int {
	f := c.flags[i]
	if f&flagSignificant == 0 {
		return 0
	}
	if f&flagNegative != 0 {
		return -1
	}
	return 1
}

// clamp1 limits a sign contribution sum to the [-1, 1] the table is keyed on.
func clamp1(n int) int {
	switch {
	case n > 0:
		return 1
	case n < 0:
		return -1
	default:
		return 0
	}
}

// refinementContext (table D.4): one for a coefficient refined for the first
// time with a significant neighbour, one for the first time without, one for
// every refinement after.
func (c *block) refinementContext(x, y int) int {
	if c.flags[c.index(x, y)]&flagRefined != 0 {
		return ctxMR0 + 2
	}
	if h, v, d := c.neighbours(x, y); h+v+d > 0 {
		return ctxMR0 + 1
	}
	return ctxMR0
}

func (c *block) signCoding(x, y int) (ctx, xorBit int) {
	i := c.index(x, y)
	h := clamp1(c.signContribution(i-1) + c.signContribution(i+1))
	v := c.signContribution(i - c.stride)
	if c.seesBelow(y) {
		v += c.signContribution(i + c.stride)
	}
	return scContext(h, clamp1(v))
}

// decision reads a significance or refinement bit: through the MQ coder under
// context cx, or as it stands in a raw pass.
func (c *codeblockDecoder) decision(cx int) int {
	if c.bypass {
		return c.raw.bit()
	}
	return c.mq.decode(cx)
}

// A raw pass carries the sign as it is, 1 for negative.
func (c *codeblockDecoder) decodeSign(x, y int) {
	i := c.index(x, y)
	var sign int
	if c.bypass {
		sign = c.raw.bit()
	} else {
		ctx, xorBit := c.signCoding(x, y)
		sign = c.mq.decode(ctx) ^ xorBit
	}
	if sign == 1 {
		c.flags[i] |= flagNegative
	}
	c.flags[i] |= flagSignificant
}

// significancePass (D.3.1): every coefficient not yet significant that has a
// significant neighbour.
func (c *codeblockDecoder) significancePass(plane uint) {
	one := uint32(1) << plane
	for x, y := range c.scan() {
		i := c.index(x, y)
		if c.flags[i]&flagSignificant != 0 {
			continue
		}
		h, v, d := c.neighbours(x, y)
		if h+v+d == 0 {
			continue
		}
		if c.decision(zcContext(c.band, h, v, d)) == 1 {
			c.mag[i] |= one
			c.decodeSign(x, y)
		}
		c.flags[i] |= flagVisited
	}
}

// refinementPass (D.3.3): coefficients already significant before this bit-plane.
func (c *codeblockDecoder) refinementPass(plane uint) {
	one := uint32(1) << plane
	for x, y := range c.scan() {
		i := c.index(x, y)
		if f := c.flags[i]; f&flagSignificant == 0 || f&flagVisited != 0 {
			continue
		}
		if c.decision(c.refinementContext(x, y)) == 1 {
			c.mag[i] |= one
		}
		c.flags[i] |= flagRefined
	}
}

// cleanupPass (D.3.4): everything the first two skipped, with the run-length
// mode that codes a whole insignificant column at once.
func (c *codeblockDecoder) cleanupPass(plane uint) {
	one := uint32(1) << plane
	for x, y0 := range c.columns() {
		y := y0
		// The run-length mode applies to a full four-row column whose coefficients are
		// all insignificant, unvisited and without a significant neighbour.
		if c.runLengthEligible(x, y0) {
			if c.mq.decode(ctxRL) == 0 {
				continue // all four stay insignificant
			}
			// Two uniform-context bits say which of the four becomes significant.
			y = y0 + (c.mq.decode(ctxUniform)<<1 | c.mq.decode(ctxUniform))
			c.mag[c.index(x, y)] |= one
			c.decodeSign(x, y)
			y++
		}
		for ; y < min(y0+4, c.h); y++ {
			i := c.index(x, y)
			if c.flags[i]&(flagSignificant|flagVisited) != 0 {
				c.flags[i] &^= flagVisited
				continue
			}
			h, v, d := c.neighbours(x, y)
			if c.mq.decode(zcContext(c.band, h, v, d)) == 1 {
				c.mag[i] |= one
				c.decodeSign(x, y)
			}
		}
	}
	// The visited marks belong to one bit-plane only.
	for i := range c.flags {
		c.flags[i] &^= flagVisited
	}
}

func (c *block) runLengthEligible(x, y0 int) bool {
	if y0+3 >= c.h {
		return false
	}
	for y := y0; y < y0+4; y++ {
		if c.flags[c.index(x, y)]&(flagSignificant|flagVisited) != 0 {
			return false
		}
		if h, v, d := c.neighbours(x, y); h+v+d != 0 {
			return false
		}
	}
	return true
}

// The encoder half of annex D: each pass walks the code-block in the same order
// as its decoding counterpart and asks the same questions of the same
// neighbourhoods.

type codeblockEncoder struct {
	*block
	mq *mqEncoder
}

// newCodeblockEncoder reports how many magnitude bit-planes the largest
// coefficient needs. A block of zeros needs none and is not coded at all.
func newCodeblockEncoder(w, h int, kind bandKind, style uint8, coeff func(x, y int) int32) (c *codeblockEncoder, planes int) {
	c = &codeblockEncoder{block: newBlock(w, h, kind, style), mq: newMQEncoder()}
	var seen uint32
	for y := range h {
		for x := range w {
			v := coeff(x, y)
			i := c.index(x, y)
			if v < 0 {
				c.flags[i] |= flagNegative
				v = -v
			}
			c.mag[i] = uint32(v)
			seen |= uint32(v)
		}
	}
	return c, bits32(seen)
}

// bits32 over the OR of every magnitude in a code-block is the number of
// bit-planes it takes.
func bits32(v uint32) int {
	n := 0
	for ; v != 0; v >>= 1 {
		n++
	}
	return n
}

// bit is whether a coefficient's magnitude reaches this bit-plane, which is to
// say whether it becomes significant here.
func (c *codeblockEncoder) bit(i int, plane uint) int {
	if c.mag[i]>>plane != 0 {
		return 1
	}
	return 0
}

// firstSignificant is what the cleanup pass's run-length mode says in a single
// decision, or -1 if no row in the column becomes significant.
func (c *codeblockEncoder) firstSignificant(x, y0 int, plane uint) int {
	for k := range 4 {
		if c.bit(c.index(x, y0+k), plane) == 1 {
			return k
		}
	}
	return -1
}

// The mark lands after the context is taken, since a coefficient does not
// contribute to its own sign context.
func (c *codeblockEncoder) encodeSign(x, y int) {
	i := c.index(x, y)
	ctx, xorBit := c.signCoding(x, y)
	sign := 0
	if c.flags[i]&flagNegative != 0 {
		sign = 1
	}
	c.mq.encode(ctx, sign^xorBit)
	c.flags[i] |= flagSignificant
}

func (c *codeblockEncoder) significancePass(plane uint) {
	for x, y := range c.scan() {
		i := c.index(x, y)
		if c.flags[i]&flagSignificant != 0 {
			continue
		}
		h, v, d := c.neighbours(x, y)
		if h+v+d == 0 {
			continue
		}
		bit := c.bit(i, plane)
		c.mq.encode(zcContext(c.band, h, v, d), bit)
		if bit == 1 {
			c.encodeSign(x, y)
		}
		c.flags[i] |= flagVisited
	}
}

func (c *codeblockEncoder) refinementPass(plane uint) {
	for x, y := range c.scan() {
		i := c.index(x, y)
		if f := c.flags[i]; f&flagSignificant == 0 || f&flagVisited != 0 {
			continue
		}
		c.mq.encode(c.refinementContext(x, y), int(c.mag[i]>>plane)&1)
		c.flags[i] |= flagRefined
	}
}

func (c *codeblockEncoder) cleanupPass(plane uint) {
	for x, y0 := range c.columns() {
		y := y0
		if c.runLengthEligible(x, y0) {
			// The whole column is insignificant, unvisited and without a significant
			// neighbour: one decision covers all four.
			first := c.firstSignificant(x, y0, plane)
			if first < 0 {
				c.mq.encode(ctxRL, 0)
				continue
			}
			c.mq.encode(ctxRL, 1)
			// Two uniform-context bits say which of the four it was.
			c.mq.encode(ctxUniform, first>>1)
			c.mq.encode(ctxUniform, first&1)
			y = y0 + first
			c.encodeSign(x, y)
			y++
		}
		for ; y < min(y0+4, c.h); y++ {
			i := c.index(x, y)
			if c.flags[i]&(flagSignificant|flagVisited) != 0 {
				c.flags[i] &^= flagVisited
				continue
			}
			h, v, d := c.neighbours(x, y)
			bit := c.bit(i, plane)
			c.mq.encode(zcContext(c.band, h, v, d), bit)
			if bit == 1 {
				c.encodeSign(x, y)
			}
		}
	}
	for i := range c.flags {
		c.flags[i] &^= flagVisited
	}
}

func (c *codeblockEncoder) encodePasses(numbps int) []byte {
	for plane, kind := range codingPasses(numbps) {
		switch kind {
		case passSignificance:
			c.significancePass(uint(plane))
		case passRefinement:
			c.refinementPass(uint(plane))
		case passCleanup:
			c.cleanupPass(uint(plane))
			if c.style&styleSegment != 0 {
				// The segmentation symbol, 0b1010, closes every cleanup pass.
				for _, bit := range [4]int{1, 0, 1, 0} {
					c.mq.encode(ctxUniform, bit)
				}
			}
		}
		if c.style&styleReset != 0 {
			c.mq.reset()
		}
	}
	return c.mq.flush()
}

// A code-block of numbps bit-planes has a cleanup pass for the first plane and
// three for each one after.
func passCount(numbps int) int {
	if numbps <= 0 {
		return 0
	}
	return 3*numbps - 2
}
