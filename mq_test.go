package jpeg2000

import (
	"math/rand/v2"
	"testing"
)

func randomInt(n int) int {
	return rand.IntN(n)
}

func TestMQRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		bits func(i int) (cx, d int)
	}{
		{"all zero in one context", func(int) (int, int) { return ctxZC0, 0 }},
		{"all one in one context", func(int) (int, int) { return ctxZC0, 1 }},
		{"alternating", func(i int) (int, int) { return ctxZC0, i & 1 }},
		{"skewed", func(i int) (int, int) { return ctxRL, min(i%17, 1) }},
		{"every context, biased", func(i int) (int, int) {
			return i % numContexts, (i / numContexts) % 5 / 4
		}},
		{"uniform context", func(int) (int, int) { return ctxUniform, randomInt(2) }},
		{"random", func(int) (int, int) { return randomInt(numContexts), randomInt(2) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, n := range []int{1, 2, 7, 64, 1000, 5000} {
				cx := make([]int, n)
				want := make([]int, n)
				enc := newMQEncoder()
				for i := range n {
					cx[i], want[i] = tt.bits(i)
					enc.encode(cx[i], want[i])
				}
				data := enc.flush()

				dec := newMQDecoder(data)
				for i := range n {
					if got := dec.decode(cx[i]); got != want[i] {
						t.Fatalf("n=%d: decision %d under context %d = %d, want %d (%d bytes)",
							n, i, cx[i], got, want[i], len(data))
					}
				}
			}
		})
	}
}

func TestMQFlushNeverEndsOnFF(t *testing.T) {
	for range 2000 {
		enc := newMQEncoder()
		for range randomInt(200) + 1 {
			enc.encode(randomInt(numContexts), randomInt(2))
		}
		if data := enc.flush(); len(data) > 0 && data[len(data)-1] == 0xFF {
			t.Fatalf("coded data ends on 0xFF: % X", data)
		}
	}
}
