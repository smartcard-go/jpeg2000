package jpeg2000

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Marker codes.
const (
	mSOC = 0xFF4F
	mSIZ = 0xFF51
	mCOD = 0xFF52
	mCOC = 0xFF53
	mTLM = 0xFF55
	mPLM = 0xFF57
	mPLT = 0xFF58
	mQCD = 0xFF5C
	mQCC = 0xFF5D
	mRGN = 0xFF5E
	mPOC = 0xFF5F
	mPPM = 0xFF60
	mPPT = 0xFF61
	mCRG = 0xFF63
	mCOM = 0xFF64
	mSOT = 0xFF90
	mSOP = 0xFF91
	mEPH = 0xFF92
	mSOD = 0xFF93
	mEOC = 0xFFD9
)

// Progression orders (table A.16).
const (
	progLRCP = iota
	progRLCP
	progRPCL
	progPCRL
	progCPRL
)

// bandKind is a subband orientation. The LL band exists only at resolution 0.
type bandKind int

const (
	bandLL bandKind = iota
	bandHL
	bandLH
	bandHH
)

// maxSamples bounds the picture Encode takes, which costs a plane of float64
// samples per component and as many coefficients again: 22 megapixels in
// colour. What the decoder takes on is DecodeOptions.MaxMemory's to say.
const maxSamples = 1 << 26

// ErrUnsupported is a codestream this decoder does not implement, as distinct
// from a malformed one. It matches [errors.ErrUnsupported].
var ErrUnsupported = fmt.Errorf("jpeg2000: %w", errors.ErrUnsupported)

// ErrLimitExceeded is an image or codestream that exceeds a memory or resource
// budget such as [DecodeOptions.MaxMemory]. It wraps [ErrUnsupported].
var ErrLimitExceeded = fmt.Errorf("%w: limit exceeded", ErrUnsupported)

type component struct {
	depth  int
	signed bool
	dx, dy int
}

type codingStyle struct {
	progression  int
	layers       int
	mct          bool
	levels       int
	xcb, ycb     uint // code-block size exponents
	cbStyle      uint8
	reversible   bool
	usePrecincts bool
	sop, eph     bool
	ppx, ppy     []uint // precinct exponents, one per resolution
}

func (c *codingStyle) precinctExp(r int) (ppx, ppy uint) {
	if !c.usePrecincts || r >= len(c.ppx) {
		return 15, 15
	}
	return c.ppx[r], c.ppy[r]
}

type quantization struct {
	style     int // 0 none (reversible), 1 scalar derived, 2 scalar expounded
	guard     int
	exponents []int
	mantissas []int
}

// stepFor follows the derived-quantization rule that reuses the LL values at
// every level (E.1.1).
func (q *quantization) stepFor(idx, levels, nb int) (exp, mant int) {
	if q.style == 1 {
		// Derived: one value, scaled by the number of levels below the band.
		e, m := q.exponents[0], q.mantissas[0]
		return e - levels + nb, m
	}
	if idx >= len(q.exponents) {
		idx = len(q.exponents) - 1
	}
	return q.exponents[idx], q.mantissas[idx]
}

type codestream struct {
	x0, y0, x1, y1     int
	tx0, ty0, txs, tys int
	comps              []component

	cod codingStyle
	coc []*codingStyle // per component, nil to use cod
	qcd quantization
	qcc []*quantization
	roi []int // per component, the region-of-interest shift
	poc []progressionChange

	tiles map[int]*tile
}

// tile keeps its component overrides by component number: a tile-part costs
// fourteen bytes, and a table per component in each would cost far more.
type tile struct {
	index int
	data  []byte
	cod   *codingStyle
	coc   map[int]*codingStyle
	qcd   *quantization
	qcc   map[int]*quantization
	roi   map[int]int
	poc   []progressionChange // its tile-parts' in turn, overriding the main header's
}

// progressionChange is one progression of a POC marker (A.6.6): the packets of
// the layers below layers, the resolutions from r0 to r1 and the components
// from c0 to c1, in the order it names — less those an earlier progression has
// already sent.
type progressionChange struct {
	r0, c0, r1, c1 int
	layers         int
	order          int
}

// maxProgressionChanges bounds a tile's progressions. Each walks every packet
// within its bounds, sent before or not, so without a bound the walk would grow
// out of proportion to the data; OpenJPEG takes no more than 31.
const maxProgressionChanges = 32

// progressionChanges are those a tile's packets follow: its own, or the main
// header's.
func (cs *codestream) progressionChanges(t *tile) []progressionChange {
	if len(t.poc) > 0 {
		return t.poc
	}
	return cs.poc
}

func (cs *codestream) styleFor(t *tile, c int) *codingStyle {
	if t != nil {
		if s := t.coc[c]; s != nil {
			return s
		}
		if t.cod != nil {
			return t.cod
		}
	}
	if c < len(cs.coc) && cs.coc[c] != nil {
		return cs.coc[c]
	}
	return &cs.cod
}

func (cs *codestream) quantFor(t *tile, c int) *quantization {
	if t != nil {
		if q := t.qcc[c]; q != nil {
			return q
		}
		if t.qcd != nil {
			return t.qcd
		}
	}
	if c < len(cs.qcc) && cs.qcc[c] != nil {
		return cs.qcc[c]
	}
	return &cs.qcd
}

func (cs *codestream) roiShift(t *tile, c int) int {
	if t != nil {
		if s, ok := t.roi[c]; ok {
			return s
		}
	}
	if c < len(cs.roi) {
		return cs.roi[c]
	}
	return 0
}

// numTilesX and numTilesY are the tile grid dimensions (B.3).
func (cs *codestream) numTilesX() int { return ceilDiv(cs.x1-cs.tx0, cs.txs) }
func (cs *codestream) numTilesY() int { return ceilDiv(cs.y1-cs.ty0, cs.tys) }

// inGrid reports whether a tile index names a tile of the grid. It divides
// rather than multiplying the two counts, whose product need not fit an int.
func (cs *codestream) inGrid(idx int) bool {
	nx, ny := cs.numTilesX(), cs.numTilesY()
	return idx >= 0 && nx > 0 && ny > 0 && idx/nx < ny
}

// tileBounds returns a tile's region on the reference grid (B.3).
// The far edge of the last tile can lie past what an int holds on a 32-bit
// platform, though the image's cannot.
func (cs *codestream) tileBounds(idx int) (x0, y0, x1, y1 int) {
	nx := cs.numTilesX()
	p, q := idx%nx, idx/nx
	x0 = max(cs.tx0+p*cs.txs, cs.x0)
	y0 = max(cs.ty0+q*cs.tys, cs.y0)
	x1 = int(min(int64(cs.tx0)+int64(p+1)*int64(cs.txs), int64(cs.x1)))
	y1 = int(min(int64(cs.ty0)+int64(q+1)*int64(cs.tys), int64(cs.y1)))
	return x0, y0, x1, y1
}

// ceilDiv and ceilDivPow2 work in 64 bits: a coordinate and a tile size each
// fit an int but their sum need not, and 32 decomposition levels shift by 32.
func ceilDiv(a, b int) int {
	if b == 0 {
		return 0
	}
	return int((int64(a) + int64(b) - 1) / int64(b))
}

func ceilDivPow2(a int, n uint) int { return int((int64(a) + 1<<n - 1) >> n) }

func parseCodestream(data []byte) (*codestream, error) {
	cs, pos, err := parseMainHeader(data)
	if err != nil {
		return nil, err
	}
	// After the main header only tile-parts follow, up to EOC.
	for pos+1 < len(data) {
		switch marker := binary.BigEndian.Uint16(data[pos:]); marker {
		case mEOC:
			return cs, nil
		case mSOT:
			if pos, err = cs.readTilePart(data, pos); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("jpeg2000: marker %04X between tile-parts", marker)
		}
	}
	return cs, nil
}

// parseMainHeader reads from SOC to the first SOT or EOC, and returns where that
// marker is: len(data) if the codestream ends first.
func parseMainHeader(data []byte) (*codestream, int, error) {
	if len(data) < 4 || binary.BigEndian.Uint16(data) != mSOC {
		return nil, 0, errors.New("jpeg2000: no SOC marker")
	}
	cs := &codestream{tiles: map[int]*tile{}}
	pos := 2
	// SIZ, COD and QCD are all required in the main header (A.5).
	var seenSIZ, seenCOD, seenQCD bool

	for pos+1 < len(data) {
		marker := binary.BigEndian.Uint16(data[pos:])
		if marker == mEOC || marker == mSOT && seenSIZ {
			break
		}
		if marker>>8 != 0xFF {
			return nil, 0, fmt.Errorf("jpeg2000: expected a marker at offset %d, got %04X", pos, marker)
		}
		// SIZ comes straight after SOC and nowhere else (A.4, A.5.1): the component
		// count and tile grid it sets size every table filled in after it.
		if !seenSIZ && marker != mSIZ {
			return nil, 0, fmt.Errorf("jpeg2000: marker %04X where SIZ belongs", marker)
		}
		if pos+4 > len(data) {
			return nil, 0, errors.New("jpeg2000: truncated marker segment")
		}
		length := int(binary.BigEndian.Uint16(data[pos+2:]))
		if length < 2 || pos+2+length > len(data) {
			return nil, 0, fmt.Errorf("jpeg2000: marker %04X has a bad length", marker)
		}
		body := data[pos+4 : pos+2+length]

		var err error
		switch marker {
		case mSIZ:
			if seenSIZ {
				err = errors.New("jpeg2000: a second SIZ marker")
			} else {
				err = cs.readSIZ(body)
			}
			seenSIZ = true
		case mCOD, mCOC, mQCD, mQCC, mRGN, mPOC:
			err = cs.applyStyle(marker, body, nil)
			seenCOD = seenCOD || marker == mCOD
			seenQCD = seenQCD || marker == mQCD
		case mCOM, mTLM, mPLM, mPLT, mCRG:
		case mPPM:
			err = fmt.Errorf("%w: packed packet headers (PPM)", ErrUnsupported)
		default:
		}
		if err != nil {
			return nil, 0, err
		}
		pos += 2 + length
	}
	switch {
	case !seenSIZ:
		return nil, 0, errors.New("jpeg2000: no SIZ marker")
	case !seenCOD:
		return nil, 0, errors.New("jpeg2000: no COD marker")
	case !seenQCD:
		return nil, 0, errors.New("jpeg2000: no QCD marker")
	}
	return cs, pos, nil
}

// readSIZ parses the image and tile geometry (A.5.1).
func (cs *codestream) readSIZ(b []byte) error {
	if len(b) < 36 {
		return errors.New("jpeg2000: short SIZ")
	}
	u32 := func(i int) int { return int(binary.BigEndian.Uint32(b[i:])) }
	cs.x1, cs.y1 = u32(2), u32(6)
	cs.x0, cs.y0 = u32(10), u32(14)
	cs.txs, cs.tys = u32(18), u32(22)
	cs.tx0, cs.ty0 = u32(26), u32(30)
	n := int(binary.BigEndian.Uint16(b[34:]))
	if n > 16384 {
		return fmt.Errorf("jpeg2000: SIZ declares %d components, past the 16384 of A.5.1", n)
	}
	if len(b) < 36+3*n {
		return errors.New("jpeg2000: short SIZ component list")
	}
	if n == 0 || cs.x1 <= cs.x0 || cs.y1 <= cs.y0 || cs.txs <= 0 || cs.tys <= 0 {
		return errors.New("jpeg2000: SIZ describes an empty image")
	}
	if cs.x0 < 0 || cs.y0 < 0 || cs.tx0 < 0 || cs.ty0 < 0 || cs.tx0 > cs.x0 || cs.ty0 > cs.y0 {
		return errors.New("jpeg2000: SIZ has an out-of-range origin")
	}
	// The rest of B.3: the image must start inside the first tile. Without it a
	// one-pixel picture can sit at the far corner of a grid with millions of
	// tiles, and every tile-part index in that grid is in range. Written as a
	// subtraction because tx0+txs overflows a 32-bit int.
	if cs.x0-cs.tx0 >= cs.txs || cs.y0-cs.ty0 >= cs.tys {
		return errors.New("jpeg2000: SIZ puts the image outside its first tile")
	}
	cs.comps = make([]component, n)
	for i := range cs.comps {
		s := b[36+3*i]
		cs.comps[i] = component{
			depth:  int(s&0x7F) + 1,
			signed: s&0x80 != 0,
			dx:     int(b[37+3*i]),
			dy:     int(b[38+3*i]),
		}
		if cs.comps[i].dx == 0 || cs.comps[i].dy == 0 {
			return errors.New("jpeg2000: SIZ has a zero subsampling factor")
		}
		if cs.comps[i].depth > 32 {
			return fmt.Errorf("%w: %d-bit components", ErrUnsupported, cs.comps[i].depth)
		}
		c := cs.comps[i]
		if ceilDiv(cs.x1, c.dx) == ceilDiv(cs.x0, c.dx) || ceilDiv(cs.y1, c.dy) == ceilDiv(cs.y0, c.dy) {
			return fmt.Errorf("jpeg2000: SIZ leaves component %d without samples", i)
		}
	}
	cs.coc = make([]*codingStyle, n)
	cs.qcc = make([]*quantization, n)
	cs.roi = make([]int, n)
	return nil
}

// applyStyle files one of the six markers where it belongs: the main header's
// defaults when t is nil, that tile-part's overrides otherwise.
func (cs *codestream) applyStyle(marker uint16, body []byte, t *tile) error {
	switch marker {
	case mCOD:
		c, err := readCOD(body)
		if err != nil {
			return err
		}
		if t != nil {
			t.cod = &c
		} else {
			cs.cod = c
		}
	case mQCD:
		q, err := readQCD(body)
		if err != nil {
			return err
		}
		if t != nil {
			t.qcd = &q
		} else {
			cs.qcd = q
		}
	case mCOC:
		return cs.readCOC(body, t)
	case mQCC:
		return cs.readQCC(body, t)
	case mRGN:
		return cs.readRGN(body, t)
	case mPOC:
		return cs.readPOC(body, t)
	}
	return nil
}

// readCOD parses a coding style default (A.6.1).
func readCOD(b []byte) (codingStyle, error) {
	if len(b) < 10 {
		return codingStyle{}, errors.New("jpeg2000: short COD")
	}
	c := codingStyle{
		usePrecincts: b[0]&0x01 != 0,
		sop:          b[0]&0x02 != 0,
		eph:          b[0]&0x04 != 0,
		progression:  int(b[1]),
		layers:       int(binary.BigEndian.Uint16(b[2:])),
		mct:          b[4] != 0,
	}
	if err := c.readSPcod(b[5:]); err != nil {
		return codingStyle{}, err
	}
	if c.layers == 0 {
		return codingStyle{}, errors.New("jpeg2000: COD declares no layers")
	}
	if c.progression > progCPRL {
		return codingStyle{}, fmt.Errorf("jpeg2000: unknown progression order %d", c.progression)
	}
	return c, nil
}

// readSPcod parses the part of COD/COC shared by both (table A.15).
func (c *codingStyle) readSPcod(b []byte) error {
	if len(b) < 5 {
		return errors.New("jpeg2000: short coding style parameters")
	}
	c.levels = int(b[0])
	c.xcb = uint(b[1]&0x0F) + 2
	c.ycb = uint(b[2]&0x0F) + 2
	c.cbStyle = b[3]
	c.reversible = b[4] == 1
	if c.levels > 32 {
		return fmt.Errorf("jpeg2000: %d decomposition levels", c.levels)
	}
	if c.xcb+c.ycb > 12 || c.xcb > 10 || c.ycb > 10 {
		return errors.New("jpeg2000: code-block size out of range")
	}
	if c.usePrecincts {
		if len(b) < 5+c.levels+1 {
			return errors.New("jpeg2000: short precinct list")
		}
		c.ppx = make([]uint, c.levels+1)
		c.ppy = make([]uint, c.levels+1)
		for i := 0; i <= c.levels; i++ {
			c.ppx[i] = uint(b[5+i] & 0x0F)
			c.ppy[i] = uint(b[5+i] >> 4)
		}
	}
	return nil
}

// readCOC parses a coding style component override (A.6.2). t is nil for the
// main header.
func (cs *codestream) readCOC(b []byte, t *tile) error {
	c, rest, err := cs.componentIndex(b)
	if err != nil {
		return err
	}
	base := cs.styleFor(t, c)
	style := *base
	style.usePrecincts = rest[0]&0x01 != 0
	if err := style.readSPcod(rest[1:]); err != nil {
		return err
	}
	if t != nil {
		if t.coc == nil {
			t.coc = map[int]*codingStyle{}
		}
		t.coc[c] = &style
	} else {
		cs.coc[c] = &style
	}
	return nil
}

// readQCD parses quantization defaults (A.6.4).
func readQCD(b []byte) (quantization, error) {
	if len(b) < 1 {
		return quantization{}, errors.New("jpeg2000: short QCD")
	}
	q := quantization{guard: int(b[0] >> 5)}
	switch b[0] & 0x1F {
	case 0:
		q.style = 0
		for _, v := range b[1:] {
			q.exponents = append(q.exponents, int(v>>3))
			q.mantissas = append(q.mantissas, 0)
		}
	case 1:
		q.style = 1
	case 2:
		q.style = 2
	default:
		return quantization{}, errors.New("jpeg2000: unknown quantization style")
	}
	if q.style != 0 {
		for i := 1; i+1 < len(b); i += 2 {
			v := binary.BigEndian.Uint16(b[i:])
			q.exponents = append(q.exponents, int(v>>11))
			q.mantissas = append(q.mantissas, int(v&0x7FF))
		}
	}
	if len(q.exponents) == 0 {
		return quantization{}, errors.New("jpeg2000: quantization carries no values")
	}
	return q, nil
}

// readQCC parses a quantization component override (A.6.5).
func (cs *codestream) readQCC(b []byte, t *tile) error {
	c, rest, err := cs.componentIndex(b)
	if err != nil {
		return err
	}
	q, err := readQCD(rest)
	if err != nil {
		return err
	}
	if t != nil {
		if t.qcc == nil {
			t.qcc = map[int]*quantization{}
		}
		t.qcc[c] = &q
	} else {
		cs.qcc[c] = &q
	}
	return nil
}

// readRGN parses a region of interest (A.6.3): how far the max-shift method,
// the one Part 1 has, scaled up one component's coefficients inside it.
func (cs *codestream) readRGN(b []byte, t *tile) error {
	c, rest, err := cs.componentIndex(b)
	if err != nil {
		return err
	}
	if len(rest) < 2 {
		return errors.New("jpeg2000: short RGN")
	}
	if rest[0] != 0 {
		return fmt.Errorf("%w: region of interest style %d", ErrUnsupported, rest[0])
	}
	if t != nil {
		if t.roi == nil {
			t.roi = map[int]int{}
		}
		t.roi[c] = int(rest[1])
	} else {
		cs.roi[c] = int(rest[1])
	}
	return nil
}

// readPOC parses progression order changes (A.6.6), appending them to the main
// header's list or the tile's. A component number takes two bytes where it
// does in COC; in one byte an end of 0 stands for 256.
func (cs *codestream) readPOC(b []byte, t *tile) error {
	size := 7
	wide := len(cs.comps) >= 257
	if wide {
		size = 9
	}
	if len(b) == 0 || len(b)%size != 0 {
		return errors.New("jpeg2000: malformed POC")
	}
	list := &cs.poc
	if t != nil {
		list = &t.poc
	}
	if len(*list)+len(b)/size > maxProgressionChanges {
		return fmt.Errorf("%w: more than %d progression order changes", ErrUnsupported, maxProgressionChanges)
	}
	u16 := func(b []byte) int { return int(binary.BigEndian.Uint16(b)) }
	for e := b; len(e) > 0; e = e[size:] {
		var pc progressionChange
		if wide {
			pc = progressionChange{r0: int(e[0]), c0: u16(e[1:]), layers: u16(e[3:]), r1: int(e[5]), c1: u16(e[6:]), order: int(e[8])}
		} else {
			pc = progressionChange{r0: int(e[0]), c0: int(e[1]), layers: u16(e[2:]), r1: int(e[4]), c1: int(e[5]), order: int(e[6])}
			if pc.c1 == 0 {
				pc.c1 = 256
			}
		}
		if pc.order > progCPRL {
			return fmt.Errorf("jpeg2000: unknown progression order %d", pc.order)
		}
		*list = append(*list, pc)
	}
	return nil
}

// The component number prefixing COC, QCC and RGN is one byte for up to 257
// components and two beyond.
func (cs *codestream) componentIndex(b []byte) (c int, rest []byte, err error) {
	if len(cs.comps) < 257 {
		if len(b) < 2 {
			return 0, nil, errors.New("jpeg2000: short component override")
		}
		c, rest = int(b[0]), b[1:]
	} else {
		if len(b) < 3 {
			return 0, nil, errors.New("jpeg2000: short component override")
		}
		c, rest = int(binary.BigEndian.Uint16(b)), b[2:]
	}
	if c >= len(cs.comps) {
		return 0, nil, fmt.Errorf("jpeg2000: override names component %d of %d", c, len(cs.comps))
	}
	return c, rest, nil
}

func (cs *codestream) readTilePart(data []byte, pos int) (int, error) {
	if pos+12 > len(data) {
		return 0, errors.New("jpeg2000: truncated SOT")
	}
	length := int(binary.BigEndian.Uint16(data[pos+2:]))
	if length != 10 {
		return 0, errors.New("jpeg2000: malformed SOT")
	}
	idx := int(binary.BigEndian.Uint16(data[pos+4:]))
	psot := int(binary.BigEndian.Uint32(data[pos+6:]))
	end := pos + psot
	if psot == 0 {
		end = len(data) // the last tile-part may run to the end of the stream
	}
	// A tile-part is at least its SOT segment plus SOD; anything shorter, or running
	// past the buffer, is taken as running to the end, which is how a truncated file
	// presents.
	if end > len(data) || end < pos+14 {
		end = len(data)
	}
	if end < pos+14 {
		return 0, errors.New("jpeg2000: truncated tile-part")
	}

	t := cs.tiles[idx]
	if t == nil {
		// Isot is a uint16, and nothing else keeps it to the tiles the grid has.
		if !cs.inGrid(idx) {
			return 0, fmt.Errorf("jpeg2000: tile-part names tile %d, outside the %d by %d grid",
				idx, cs.numTilesX(), cs.numTilesY())
		}
		t = &tile{index: idx}
		cs.tiles[idx] = t
	}

	p := pos + 12
	for p+1 < end {
		marker := binary.BigEndian.Uint16(data[p:])
		if marker == mSOD {
			p += 2
			break
		}
		if p+4 > end {
			return 0, errors.New("jpeg2000: truncated tile-part header")
		}
		segLen := int(binary.BigEndian.Uint16(data[p+2:]))
		if segLen < 2 || p+2+segLen > end {
			return 0, errors.New("jpeg2000: bad tile-part marker length")
		}
		body := data[p+4 : p+2+segLen]
		var err error
		switch marker {
		case mCOD, mCOC, mQCD, mQCC, mRGN, mPOC:
			err = cs.applyStyle(marker, body, t)
		case mPPT:
			err = fmt.Errorf("%w: packed packet headers (PPT)", ErrUnsupported)
		}
		if err != nil {
			return 0, err
		}
		p += 2 + segLen
	}
	t.data = append(t.data, data[p:end]...)
	return end, nil
}

// The encoder's half of annex A: one tile, one quality layer, LRCP progression.

type markers struct{ out []byte }

func (m *markers) u8(v int)  { m.out = append(m.out, byte(v)) }
func (m *markers) u16(v int) { m.out = binary.BigEndian.AppendUint16(m.out, uint16(v)) }
func (m *markers) u32(v int) { m.out = binary.BigEndian.AppendUint32(m.out, uint32(v)) }

func (m *markers) segment(code int, body []byte) {
	m.u16(code)
	m.u16(len(body) + 2)
	m.out = append(m.out, body...)
}

func (cs *codestream) writeMainHeader(m *markers) {
	m.u16(mSOC)

	siz := &markers{}
	siz.u16(0) // Rsiz: no restrictions on the codestream
	siz.u32(cs.x1)
	siz.u32(cs.y1)
	siz.u32(cs.x0)
	siz.u32(cs.y0)
	siz.u32(cs.txs)
	siz.u32(cs.tys)
	siz.u32(cs.tx0)
	siz.u32(cs.ty0)
	siz.u16(len(cs.comps))
	for _, c := range cs.comps {
		s := c.depth - 1
		if c.signed {
			s |= 0x80
		}
		siz.u8(s)
		siz.u8(c.dx)
		siz.u8(c.dy)
	}
	m.segment(mSIZ, siz.out)

	cod := &markers{}
	cod.u8(0) // Scod: default precincts, no SOP or EPH markers
	cod.u8(cs.cod.progression)
	cod.u16(cs.cod.layers)
	if cs.cod.mct {
		cod.u8(1)
	} else {
		cod.u8(0)
	}
	cod.u8(cs.cod.levels)
	cod.u8(int(cs.cod.xcb) - 2)
	cod.u8(int(cs.cod.ycb) - 2)
	cod.u8(int(cs.cod.cbStyle))
	if cs.cod.reversible {
		cod.u8(1)
	} else {
		cod.u8(0)
	}
	m.segment(mCOD, cod.out)

	qcd := &markers{}
	qcd.u8(cs.qcd.guard<<5 | cs.qcd.style)
	for i, e := range cs.qcd.exponents {
		if cs.qcd.style == 0 {
			qcd.u8(e << 3)
		} else {
			qcd.u16(e<<11 | cs.qcd.mantissas[i])
		}
	}
	m.segment(mQCD, qcd.out)
}

// Psot spans the whole tile-part, from the first byte of SOT to the last of data.
func (m *markers) writeTilePart(index int, data []byte) {
	const sotOverhead = 12 + 2 // the SOT marker segment, plus SOD
	sot := &markers{}
	sot.u16(index)
	sot.u32(sotOverhead + len(data))
	sot.u8(0) // TPsot: the first, and only, tile-part of this tile
	sot.u8(1) // TNsot: how many there are
	m.segment(mSOT, sot.out)
	m.u16(mSOD)
	m.out = append(m.out, data...)
}
