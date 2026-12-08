package jpeg2000

import (
	"math"
	"sync"
)

// The inverse discrete wavelet transform of ISO/IEC 15444-1 annex F: the
// reversible 5/3 integer filter and the irreversible 9/7 float one, both as
// lifting steps over a symmetrically extended signal.

// sample is what a plane holds. The decoder takes float32, as OpenJPEG does,
// wherever that is exact: the 5/3 filter's integers stay below 2^24 for
// components of up to sixteen bits. Deeper ones, and the encoder, take float64.
type sample interface{ float32 | float64 }

// Lifting coefficients of the 9/7 filter (table F.4).
const (
	dwtAlpha = -1.586134342059924
	dwtBeta  = -0.052980118572961
	dwtGamma = 0.882911075530934
	dwtDelta = 0.443506852043971
	dwtK     = 1.230174104914001
)

// dwtMargin: the lifting steps reach two samples out, and the outermost is
// computed one sample beyond the signal.
const dwtMargin = 4

// signal has room for the symmetric extension on both sides, addressed by the
// absolute coordinates the standard uses.
type signal[T sample] struct {
	buf    []T
	i0, i1 int
}

func newSignal[T sample](capacity int) *signal[T] {
	return &signal[T]{buf: make([]T, capacity+2*dwtMargin)}
}

func (s *signal[T]) at(i int) *T { return &s.buf[i-s.i0+dwtMargin] }

// extend is the periodic symmetric extension of F.3.7, mirroring about the first
// and last sample without repeating them.
func (s *signal[T]) extend() {
	n := s.i1 - s.i0
	if n == 1 {
		for k := 1; k <= dwtMargin; k++ {
			*s.at(s.i0 - k) = *s.at(s.i0)
			*s.at(s.i0 + k) = *s.at(s.i0)
		}
		return
	}
	for k := 1; k <= dwtMargin; k++ {
		*s.at(s.i0 - k) = *s.at(s.i0 + mirror(k, n))
		*s.at(s.i1 - 1 + k) = *s.at(s.i1 - 1 - mirror(k, n))
	}
}

// mirror folds an offset into [0, n) by reflection, which is what the extension
// does when the margin exceeds the signal length.
func mirror(k, n int) int {
	period := 2 * (n - 1)
	k %= period
	if k >= n {
		k = period - k
	}
	return k
}

// single is the degenerate one-sample signal (F.3.7): an even coordinate passes
// through, an odd one is halved.
func (s *signal[T]) single() bool {
	if s.i1-s.i0 != 1 {
		return false
	}
	if s.i0&1 == 1 {
		*s.at(s.i0) /= 2
	}
	return true
}

// inverse53 is the reversible filter of F.3.8.2, in integers.
func (s *signal[T]) inverse53() {
	if s.single() {
		return
	}
	s.extend()
	for i := firstEven(s.i0); i < s.i1; i += 2 {
		y := int64(*s.at(i))
		l, r := int64(*s.at(i - 1)), int64(*s.at(i + 1))
		*s.at(i) = T(y - floorDiv(l+r+2, 4))
	}
	s.extend()
	for i := firstOdd(s.i0); i < s.i1; i += 2 {
		y := int64(*s.at(i))
		l, r := int64(*s.at(i - 1)), int64(*s.at(i + 1))
		*s.at(i) = T(y + floorDiv(l+r, 2))
	}
}

// inverse97 is the irreversible filter of F.3.8.2: undo the scaling, then the
// four lifting steps in reverse with their signs flipped. Every step reads the
// neighbours the step before it wrote, so the symmetric extension is refreshed
// between them.
func (s *signal[T]) inverse97() {
	if s.single() {
		return
	}
	lift := func(first func(int) int, c T) {
		s.extend()
		for i := first(s.i0); i < s.i1; i += 2 {
			*s.at(i) -= c * (*s.at(i - 1) + *s.at(i + 1))
		}
	}
	s.extend()
	for i := firstEven(s.i0); i < s.i1; i += 2 {
		*s.at(i) *= dwtK
	}
	for i := firstOdd(s.i0); i < s.i1; i += 2 {
		*s.at(i) /= dwtK
	}
	lift(firstEven, dwtDelta)
	lift(firstOdd, dwtGamma)
	lift(firstEven, dwtBeta)
	lift(firstOdd, dwtAlpha)
}

// They work for negative indices, which the extension reaches.
func firstEven(i int) int {
	if i&1 != 0 {
		return i + 1
	}
	return i
}

func firstOdd(i int) int {
	if i&1 == 0 {
		return i + 1
	}
	return i
}

// floorDiv rounds towards negative infinity, which the 5/3 filter's floor()
// calls require for negative coefficients.
func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// plane is addressed by the absolute coordinates of its tile-component region.
type plane[T sample] struct {
	x0, y0, x1, y1 int
	data           []T
}

func newPlane[T sample](x0, y0, x1, y1 int) *plane[T] {
	return &plane[T]{x0: x0, y0: y0, x1: x1, y1: y1, data: make([]T, max(0, (x1-x0)*(y1-y0)))}
}

func (p *plane[T]) w() int { return p.x1 - p.x0 }
func (p *plane[T]) h() int { return p.y1 - p.y0 }

func (p *plane[T]) at(x, y int) *T { return &p.data[(y-p.y0)*p.w()+x-p.x0] }

// reconstruct is the multi-level inverse transform of F.3.2. Each resolution's
// code-blocks are decoded straight into the plane it is interleaved into, so
// the coefficients take no room beyond the two planes the transform works
// between, and a code-block without data takes none.
func reconstruct[T sample](tc *tileComponent, depth int, bud *budget) (*plane[T], error) {
	res0 := &tc.res[0]
	cur, err := takePlane[T](bud, "a tile-component's transform", res0.x0, res0.y0, res0.x1, res0.y1)
	if err != nil {
		return nil, err
	}
	for bi := range res0.bands {
		if err := decodeBand(tc, &res0.bands[bi], depth, place(cur, 1, 0, 0)); err != nil {
			return nil, err
		}
	}

	for r := 1; r < len(tc.res); r++ {
		res := &tc.res[r]
		next, err := takePlane[T](bud, "a tile-component's transform", res.x0, res.y0, res.x1, res.y1)
		if err != nil {
			return nil, err
		}
		bud.give(int64(len(cur.data)), sizeOf[T]())
		if next.w() == 0 || next.h() == 0 {
			cur = next
			continue
		}
		// 2D_INTERLEAVE (F.3.3): the low-pass plane at even coordinates, the three
		// high-pass bands at the odd ones.
		for y := cur.y0; y < cur.y1; y++ {
			for x := cur.x0; x < cur.x1; x++ {
				if 2*x < next.x1 && 2*y < next.y1 && 2*x >= next.x0 && 2*y >= next.y0 {
					*next.at(2*x, 2*y) = *cur.at(x, y)
				}
			}
		}
		for bi := range res.bands {
			b := &res.bands[bi]
			var ox, oy int
			switch b.kind {
			case bandLL: // the low-pass plane, already in place above
			case bandHL:
				ox = 1
			case bandLH:
				oy = 1
			case bandHH:
				ox, oy = 1, 1
			}
			if err := decodeBand(tc, b, depth, place(next, 2, ox, oy)); err != nil {
				return nil, err
			}
		}

		// HOR_SR then VER_SR (F.3.4).
		filterRows(next, synthesis[T](tc.style.reversible))
		filterColumns(next, synthesis[T](tc.style.reversible))
		cur = next
	}
	return cur, nil
}

// place puts a subband coefficient at (x, y) into p at (scale*x+ox, scale*y+oy).
func place[T sample](p *plane[T], scale, ox, oy int) func(x, y int, v float64) {
	return func(x, y int, v float64) {
		nx, ny := scale*x+ox, scale*y+oy
		if nx >= p.x0 && nx < p.x1 && ny >= p.y0 && ny < p.y1 {
			*p.at(nx, ny) = T(v)
		}
	}
}

// The analysis half of annex F. Each filter is its synthesis run backwards: the
// same lifting steps in the opposite order with the opposite signs.

// forward53 is the reversible analysis filter (F.4.8.1).
func (s *signal[T]) forward53() {
	if s.singleForward() {
		return
	}
	s.extend()
	for i := firstOdd(s.i0); i < s.i1; i += 2 {
		l, r := int64(*s.at(i - 1)), int64(*s.at(i + 1))
		*s.at(i) = T(int64(*s.at(i)) - floorDiv(l+r, 2))
	}
	s.extend()
	for i := firstEven(s.i0); i < s.i1; i += 2 {
		l, r := int64(*s.at(i - 1)), int64(*s.at(i + 1))
		*s.at(i) = T(int64(*s.at(i)) + floorDiv(l+r+2, 4))
	}
}

// forward97 is the irreversible analysis filter (F.4.8.2).
func (s *signal[T]) forward97() {
	if s.singleForward() {
		return
	}
	lift := func(first func(int) int, c T) {
		s.extend()
		for i := first(s.i0); i < s.i1; i += 2 {
			*s.at(i) += c * (*s.at(i - 1) + *s.at(i + 1))
		}
	}
	lift(firstOdd, dwtAlpha)
	lift(firstEven, dwtBeta)
	lift(firstOdd, dwtGamma)
	lift(firstEven, dwtDelta)
	for i := firstOdd(s.i0); i < s.i1; i += 2 {
		*s.at(i) *= dwtK
	}
	for i := firstEven(s.i0); i < s.i1; i += 2 {
		*s.at(i) /= dwtK
	}
}

// singleForward is the degenerate one-sample signal of F.4.8.
func (s *signal[T]) singleForward() bool {
	if s.i1-s.i0 != 1 {
		return false
	}
	if s.i0&1 == 1 {
		*s.at(s.i0) *= 2
	}
	return true
}

// filterRows and filterColumns are between them the whole two-dimensional
// transform in either direction.
func filterRows[T sample](p *plane[T], filter func(*signal[T])) {
	s := newSignal[T](p.w() + 2)
	for y := p.y0; y < p.y1; y++ {
		s.i0, s.i1 = p.x0, p.x1
		for x := p.x0; x < p.x1; x++ {
			*s.at(x) = *p.at(x, y)
		}
		filter(s)
		for x := p.x0; x < p.x1; x++ {
			*p.at(x, y) = *s.at(x)
		}
	}
}

func filterColumns[T sample](p *plane[T], filter func(*signal[T])) {
	s := newSignal[T](p.h() + 2)
	for x := p.x0; x < p.x1; x++ {
		s.i0, s.i1 = p.y0, p.y1
		for y := p.y0; y < p.y1; y++ {
			*s.at(y) = *p.at(x, y)
		}
		filter(s)
		for y := p.y0; y < p.y1; y++ {
			*p.at(x, y) = *s.at(y)
		}
	}
}

func analysis[T sample](reversible bool) func(*signal[T]) {
	if reversible {
		return (*signal[T]).forward53
	}
	return (*signal[T]).forward97
}

func synthesis[T sample](reversible bool) func(*signal[T]) {
	if reversible {
		return (*signal[T]).inverse53
	}
	return (*signal[T]).inverse97
}

// decompose runs the columns first, then the rows, undoing the rows-then-columns
// of the synthesis. Afterwards the low-pass samples sit at the even coordinates
// and the three high-pass bands at the odd ones.
func decompose(p *plane[float64], reversible bool) {
	if p.w() == 0 || p.h() == 0 {
		return
	}
	filterColumns(p, analysis[float64](reversible))
	filterRows(p, analysis[float64](reversible))
}

// deinterleave takes the samples whose coordinates have the band's parity, on
// the band's own grid (F.4.3, backwards).
func deinterleave(p *plane[float64], kind bandKind, out *plane[float64]) {
	var ox, oy int
	switch kind {
	case bandLL:
	case bandHL:
		ox = 1
	case bandLH:
		oy = 1
	case bandHH:
		ox, oy = 1, 1
	}
	for y := out.y0; y < out.y1; y++ {
		for x := out.x0; x < out.x1; x++ {
			nx, ny := 2*x+ox, 2*y+oy
			if nx < p.x0 || nx >= p.x1 || ny < p.y0 || ny >= p.y1 {
				continue
			}
			*out.at(x, y) = *p.at(nx, ny)
		}
	}
}

// synthesisNorm is the L2 norm of a subband's synthesis basis function: the
// energy one coefficient puts into the picture, which decides how coarsely the
// subband may be quantized. It is measured rather than tabulated — a unit
// coefficient through the very inverse transform the decoder runs — so nothing
// can go stale if the filter changes. Measuring takes a signal twice as long
// for every level, though, and past a dozen the norm grows by √2 a level to
// within a part in 10^8, so it is carried on from there.
func synthesisNorm(nb int, highpass bool) float64 {
	norms := measuredNorms()[0]
	if highpass {
		norms = measuredNorms()[1]
	}
	if nb < len(norms) {
		return norms[nb]
	}
	last := len(norms) - 1
	return norms[last] * math.Pow(math.Sqrt2, float64(nb-last))
}

// measuredNorms holds synthesisNorm for up to twelve levels, the lowpass then
// the highpass, measured once.
var measuredNorms = sync.OnceValue(func() (norms [2][13]float64) {
	for h := range norms {
		for nb := range norms[h] {
			norms[h][nb] = measureNorm(nb, h == 1)
		}
	}
	return norms
})

func measureNorm(nb int, highpass bool) float64 {
	// Wide enough that the basis function never meets its own reflection.
	const width = 64
	low := make([]float64, width)
	high := make([]float64, width)
	if highpass {
		high[width/2] = 1
	} else {
		low[width/2] = 1
	}

	// One synthesis for the subband's own level, then lowpass syntheses the rest of
	// the way up, which is the path a coefficient takes.
	for range nb {
		n := 2 * len(low)
		s := newSignal[float64](n + 2)
		s.i0, s.i1 = 0, n
		for i := range low {
			*s.at(2 * i) = low[i]
			*s.at(2*i + 1) = high[i]
		}
		s.inverse97()
		low, high = make([]float64, n), make([]float64, n)
		for i := range low {
			low[i] = *s.at(i)
		}
	}

	var energy float64
	for _, v := range low {
		energy += v * v
	}
	return math.Sqrt(energy)
}

// A subband's 2D synthesis norm is separable: the product of the two 1D ones.
func bandNorm(kind bandKind, nb int) float64 {
	lo, hi := synthesisNorm(nb, false), synthesisNorm(nb, true)
	switch kind {
	case bandLL:
		return lo * lo
	case bandHL, bandLH:
		return hi * lo
	default: // bandHH
		return hi * hi
	}
}
