package jpeg2000

import (
	"math"
	"testing"
)

func load(x []float64, i0, i1 int) *signal[float64] {
	s := newSignal[float64](len(x) + 2)
	s.i0, s.i1 = i0, i1
	for i := i0; i < i1; i++ {
		*s.at(i) = x[i-i0]
	}
	return s
}

func (s *signal[T]) samples() []T {
	out := make([]T, s.i1-s.i0)
	for i := s.i0; i < s.i1; i++ {
		out[i-s.i0] = *s.at(i)
	}
	return out
}

func randomSignal(n int) []float64 {
	x := make([]float64, n)
	for i := range x {
		x[i] = float64(randomInt(512) - 256)
	}
	return x
}

func TestInverse53RoundTrip(t *testing.T) {
	for _, i0 := range []int{0, 1, 2, 7} {
		for n := 1; n <= 40; n++ {
			x := randomSignal(n)
			s := load(x, i0, i0+n)
			s.forward53()
			s.inverse53()
			for i, got := range s.samples() {
				if got != x[i] {
					t.Fatalf("i0=%d n=%d: sample %d = %v, want %v", i0, n, i, got, x[i])
				}
			}
		}
	}
}

func TestInverse97RoundTrip(t *testing.T) {
	for _, i0 := range []int{0, 1, 2, 7} {
		for n := 1; n <= 40; n++ {
			x := randomSignal(n)
			s := load(x, i0, i0+n)
			s.forward97()
			s.inverse97()
			for i, got := range s.samples() {
				if math.Abs(got-x[i]) > 1e-9 {
					t.Fatalf("i0=%d n=%d: sample %d = %g, want %g", i0, n, i, got, x[i])
				}
			}
		}
	}
}
