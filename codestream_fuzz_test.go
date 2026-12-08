package jpeg2000

import "testing"

// FuzzParseCodestream parses and builds the geometry of every tile, which is
// where marker data indexes tables; small seeds keep it to thousands of inputs
// a second.
func FuzzParseCodestream(f *testing.F) {
	f.Add(writeCodestream(aCodestream(8, 8), []byte{0}))

	tiled := aCodestream(20, 12)
	tiled.txs, tiled.tys = 8, 8
	tiled.comps = append(tiled.comps, component{depth: 12, dx: 2, dy: 1}, component{depth: 8, signed: true, dx: 1, dy: 2})
	tiled.cod.levels = 2
	f.Add(writeCodestream(tiled, []byte{0x80}, nil, []byte{0, 0}))

	// A main-header COC, QCC, RGN and POC, and a tile-part header overriding all
	// four, the COC with precincts.
	m := &markers{}
	tiled.writeMainHeader(m)
	m.segment(mCOC, []byte{1, 0, 1, 2, 2, 0, 1})
	m.segment(mQCC, []byte{2, 0x40, 0x48})
	m.segment(mRGN, []byte{1, 0, 4})
	m.segment(mPOC, []byte{0, 0, 0, 1, 3, 3, progRPCL})
	sot := &markers{}
	sot.u16(0)
	sot.u32(12 + 12 + 7 + 7 + 11 + 2 + 1)
	sot.u8(0)
	sot.u8(1)
	m.segment(mSOT, sot.out)
	m.segment(mCOC, []byte{2, 1, 0, 2, 2, 8, 1, 0x22})
	m.segment(mQCC, []byte{1, 0x40, 0x48})
	m.segment(mRGN, []byte{2, 0, 3})
	m.segment(mPOC, []byte{1, 1, 0, 1, 2, 0, progCPRL})
	m.u16(mSOD)
	m.out = append(m.out, 0)
	m.u16(mEOC)
	f.Add(m.out)

	f.Fuzz(func(t *testing.T, data []byte) {
		cs, err := parseCodestream(data)
		if err != nil {
			return
		}
		if n := len(cs.comps); n < 1 || n > 16384 {
			t.Fatalf("%d components", n)
		}
		for idx, tl := range cs.tiles {
			if !cs.inGrid(idx) {
				t.Fatalf("tile %d outside the grid", idx)
			}
			for c := range tl.coc {
				if c >= len(cs.comps) {
					t.Fatalf("an override for component %d of %d", c, len(cs.comps))
				}
			}
			for c := range tl.qcc {
				if c >= len(cs.comps) {
					t.Fatalf("an override for component %d of %d", c, len(cs.comps))
				}
			}
			for c := range tl.roi {
				if c >= len(cs.comps) {
					t.Fatalf("an override for component %d of %d", c, len(cs.comps))
				}
			}
			if len(tl.poc) > maxProgressionChanges {
				t.Fatalf("%d progression order changes", len(tl.poc))
			}
			tx0, ty0, tx1, ty1 := cs.tileBounds(idx)
			bud := &budget{left: 1 << 20}
			for c := range cs.comps {
				_ = cs.quantFor(tl, c)
				if _, err := buildTileComponent(cs, tl, c, tx0, ty0, tx1, ty1, bud); err != nil {
					break
				}
			}
		}
	})
}
