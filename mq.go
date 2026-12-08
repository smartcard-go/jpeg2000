package jpeg2000

// The MQ arithmetic decoder of ISO/IEC 15444-1 annex C — the same coder JBIG2
// uses. Every coefficient bit comes through here, driven by a context whose
// probability state adapts as the pass proceeds.

// mqState is one row of the Qe table (table C.2).
type mqState struct {
	qe         uint32
	nmps, nlps uint8
	switchMPS  bool
}

var mqStates = [47]mqState{
	{0x5601, 1, 1, true},
	{0x3401, 2, 6, false},
	{0x1801, 3, 9, false},
	{0x0AC1, 4, 12, false},
	{0x0521, 5, 29, false},
	{0x0221, 38, 33, false},
	{0x5601, 7, 6, true},
	{0x5401, 8, 14, false},
	{0x4801, 9, 14, false},
	{0x3801, 10, 14, false},
	{0x3001, 11, 17, false},
	{0x2401, 12, 18, false},
	{0x1C01, 13, 20, false},
	{0x1601, 29, 21, false},
	{0x5601, 15, 14, true},
	{0x5401, 16, 14, false},
	{0x5101, 17, 15, false},
	{0x4801, 18, 16, false},
	{0x3801, 19, 17, false},
	{0x3401, 20, 18, false},
	{0x3001, 21, 19, false},
	{0x2801, 22, 19, false},
	{0x2401, 23, 20, false},
	{0x2201, 24, 21, false},
	{0x1C01, 25, 22, false},
	{0x1801, 26, 23, false},
	{0x1601, 27, 24, false},
	{0x1401, 28, 25, false},
	{0x1201, 29, 26, false},
	{0x1101, 30, 27, false},
	{0x0AC1, 31, 28, false},
	{0x09C1, 32, 29, false},
	{0x08A1, 33, 30, false},
	{0x0521, 34, 31, false},
	{0x0441, 35, 32, false},
	{0x02A1, 36, 33, false},
	{0x0221, 37, 34, false},
	{0x0141, 38, 35, false},
	{0x0111, 39, 36, false},
	{0x0085, 40, 37, false},
	{0x0049, 41, 38, false},
	{0x0025, 42, 39, false},
	{0x0015, 43, 40, false},
	{0x0009, 44, 41, false},
	{0x0005, 45, 42, false},
	{0x0001, 45, 43, false},
	{0x5601, 46, 46, false},
}

// Context labels of annex D: nine zero coding contexts, five for sign coding,
// three for magnitude refinement, then run-length and uniform.
const (
	ctxZC0      = 0
	ctxSC0      = 9
	ctxMR0      = 14
	ctxRL       = 17
	ctxUniform  = 18
	numContexts = 19
)

type mqDecoder struct {
	data []byte
	bp   int    // index of the byte in C's high position
	c    uint32 // code register
	a    uint32 // interval register
	ct   int    // bits left before the next byte is needed

	index [numContexts]uint8
	mps   [numContexts]uint8
}

func newMQDecoder(data []byte) *mqDecoder {
	d := &mqDecoder{data: data}
	d.reset()
	d.init()
	return d
}

// reset restores the initial context states without rewinding the data, which is
// what the RESET code-block style asks for between passes.
func (d *mqDecoder) reset() {
	d.index = [numContexts]uint8{}
	d.mps = [numContexts]uint8{}
	d.index[ctxZC0] = 4
	d.index[ctxRL] = 3
	d.index[ctxUniform] = 46
}

// init is INITDEC (figure C.20).
func (d *mqDecoder) init() {
	d.bp = 0
	d.c = uint32(d.byteAt(0)) << 16
	d.byteIn()
	d.c <<= 7
	d.ct -= 7
	d.a = 0x8000
}

// restart is INITDEC on the next codeword segment: the coder starts afresh on its
// bytes, and the contexts carry on from the segment before (D.4.1).
func (d *mqDecoder) restart(data []byte) {
	d.data = data
	d.init()
}

// byteAt reads 0xFF past the end. A truncated or deliberately shortened
// code-block is normal in JPEG 2000 — the coder is meant to run off the end and
// keep producing plausible bits.
func (d *mqDecoder) byteAt(i int) byte {
	if i < 0 || i >= len(d.data) {
		return 0xFF
	}
	return d.data[i]
}

// byteIn is BYTEIN (figure C.19), including the 0xFF stuffing rule.
func (d *mqDecoder) byteIn() {
	if d.byteAt(d.bp) == 0xFF {
		if d.byteAt(d.bp+1) > 0x8F {
			d.c += 0xFF00
			d.ct = 8
		} else {
			d.bp++
			d.c += uint32(d.byteAt(d.bp)) << 9
			d.ct = 7
		}
	} else {
		d.bp++
		d.c += uint32(d.byteAt(d.bp)) << 8
		d.ct = 8
	}
}

// decode is DECODE (figure C.16): one bit under context cx.
func (d *mqDecoder) decode(cx int) int {
	st := &mqStates[d.index[cx]]
	qe := st.qe
	d.a -= qe

	var bit int
	if (d.c >> 16) < qe {
		// LPS exchange (figure C.18), then renormalize.
		if d.a < qe {
			bit = int(d.mps[cx])
			d.index[cx] = st.nmps
		} else {
			bit = int(1 - d.mps[cx])
			if st.switchMPS {
				d.mps[cx] = 1 - d.mps[cx]
			}
			d.index[cx] = st.nlps
		}
		d.a = qe
		d.renorm()
		return bit
	}

	d.c -= qe << 16
	if d.a&0x8000 != 0 {
		return int(d.mps[cx])
	}
	// MPS exchange (figure C.17), then renormalize.
	if d.a < qe {
		bit = int(1 - d.mps[cx])
		if st.switchMPS {
			d.mps[cx] = 1 - d.mps[cx]
		}
		d.index[cx] = st.nlps
	} else {
		bit = int(d.mps[cx])
		d.index[cx] = st.nmps
	}
	d.renorm()
	return bit
}

// renorm is RENORMD (figure C.21).
func (d *mqDecoder) renorm() {
	for {
		if d.ct == 0 {
			d.byteIn()
		}
		d.a <<= 1
		d.c <<= 1
		d.ct--
		if d.a&0x8000 != 0 {
			return
		}
	}
}

// rawDecoder reads the bits of a pass the bypass style leaves raw, as they stand
// in its segment: most significant first, with a bit stuffed after each 0xFF
// (D.6). At a marker, or past the end, it reads ones, as OpenJPEG's does.
type rawDecoder struct {
	data []byte
	pos  int
	c    byte // the byte being read
	ct   int  // its bits still to read
}

func (r *rawDecoder) bit() int {
	if r.ct == 0 {
		next := byte(0xFF)
		if r.pos < len(r.data) {
			next = r.data[r.pos]
		}
		switch {
		case r.c == 0xFF && next > 0x8F:
			r.ct = 8
		case r.c == 0xFF:
			r.c, r.ct = next, 7
			r.pos++
		default:
			r.c, r.ct = next, 8
			r.pos++
		}
	}
	r.ct--
	return int(r.c>>r.ct) & 1
}

// The encoder half of annex C: the same state machine driven the other way, so a
// context's probability estimate follows the path the decoder will follow.

type mqEncoder struct {
	// buf holds one sacrificial byte before the coded data, which BYTEOUT's carry
	// propagation needs somewhere to land. bytes() drops it.
	buf []byte
	bp  int // index in buf of B, the byte a carry would go into
	c   uint32
	a   uint32
	ct  int

	index [numContexts]uint8
	mps   [numContexts]uint8
}

// newMQEncoder is INITENC (figure C.10).
func newMQEncoder() *mqEncoder {
	e := &mqEncoder{buf: make([]byte, 1, 64), a: 0x8000, ct: 12}
	e.reset()
	return e
}

func (e *mqEncoder) reset() {
	e.index = [numContexts]uint8{}
	e.mps = [numContexts]uint8{}
	e.index[ctxZC0] = 4
	e.index[ctxRL] = 3
	e.index[ctxUniform] = 46
}

// encode is ENCODE (figure C.7): one decision under context cx.
func (e *mqEncoder) encode(cx, d int) {
	if d == int(e.mps[cx]) {
		e.codeMPS(cx)
		return
	}
	e.codeLPS(cx)
}

// codeMPS is CODEMPS (figure C.12).
func (e *mqEncoder) codeMPS(cx int) {
	st := &mqStates[e.index[cx]]
	e.a -= st.qe
	if e.a&0x8000 != 0 {
		e.c += st.qe
		return
	}
	if e.a < st.qe {
		e.a = st.qe
	} else {
		e.c += st.qe
	}
	e.index[cx] = st.nmps
	e.renorm()
}

// codeLPS is CODELPS (figure C.13). The conditional exchange asks the old state
// whether the sense of the MPS flips, so that runs before the state advances.
func (e *mqEncoder) codeLPS(cx int) {
	st := &mqStates[e.index[cx]]
	e.a -= st.qe
	if e.a < st.qe {
		e.c += st.qe
	} else {
		e.a = st.qe
	}
	if st.switchMPS {
		e.mps[cx] = 1 - e.mps[cx]
	}
	e.index[cx] = st.nlps
	e.renorm()
}

// renorm is RENORME (figure C.14).
func (e *mqEncoder) renorm() {
	for {
		e.a <<= 1
		e.c <<= 1
		e.ct--
		if e.ct == 0 {
			e.byteOut()
		}
		if e.a&0x8000 != 0 {
			return
		}
	}
}

// byteOut is BYTEOUT (figure C.8): it carries into the byte already written when
// the register overflowed, and stuffs a bit after a 0xFF so no marker can appear.
func (e *mqEncoder) byteOut() {
	switch {
	case e.buf[e.bp] == 0xFF:
		e.emit(20, 0xFFFFF, 7)
	case e.c&0x8000000 == 0:
		e.emit(19, 0x7FFFF, 8)
	default:
		e.buf[e.bp]++
		if e.buf[e.bp] == 0xFF {
			e.c &= 0x7FFFFFF
			e.emit(20, 0xFFFFF, 7)
		} else {
			e.emit(19, 0x7FFFF, 8)
		}
	}
}

func (e *mqEncoder) emit(shift uint, mask uint32, ct int) {
	e.buf = append(e.buf, byte(e.c>>shift))
	e.bp = len(e.buf) - 1
	e.c &= mask
	e.ct = ct
}

// flush is FLUSH (figure C.11): it sets as many of the remaining interval's bits
// to 1 as it can, pushes the register out, and drops a trailing 0xFF, which a
// code-block may not end on.
func (e *mqEncoder) flush() []byte {
	tempc := e.c + e.a
	e.c |= 0xFFFF
	if e.c >= tempc {
		e.c -= 0x8000
	}
	e.c <<= uint(e.ct)
	e.byteOut()
	e.c <<= uint(e.ct)
	e.byteOut()

	end := len(e.buf)
	if e.buf[end-1] == 0xFF {
		end--
	}
	return e.buf[1:end]
}
