package jpeg2000

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestDecodeConfigEnforcesSizeLimit(t *testing.T) {
	// An unbounded stream of zeros never terminates a codestream header;
	// DecodeConfig must stop at maxConfigBytes rather than OOMing.
	r := io.LimitReader(zeroReader{}, maxConfigBytes*2)
	_, err := DecodeConfig(r)
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("DecodeConfig(oversized) = %v, want ErrLimitExceeded", err)
	}
}

func TestBudgetTakeAreaPreventsInt64Overflow(t *testing.T) {
	b := (&DecodeOptions{MaxMemory: 1 << 20}).budget()
	// 4_000_000_000 * 4_000_000_000 overflows signed int64 to a negative value.
	if err := b.takeArea(4_000_000_000, 4_000_000_000, 4, "overflow"); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("takeArea(overflow) = %v, want ErrLimitExceeded", err)
	}
	if err := b.take(-1, 4, "negative"); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("take(-1) = %v, want ErrLimitExceeded", err)
	}
}

func TestDecodeRejectsOverflowingDimensions(t *testing.T) {
	// Build a minimal SOC + SIZ + COD + QCD + SOT + SOD codestream whose
	// x1=0xFFFFFFFF, y1=0xFFFFFFFF would overflow int64 w*h if unchecked.
	var m markers
	m.u16(mSOC)
	var siz markers
	siz.u16(0)          // Rsiz
	siz.u32(0xFFFFFFFF) // Xsiz
	siz.u32(0xFFFFFFFF) // Ysiz
	siz.u32(0)          // XOsiz
	siz.u32(0)          // YOsiz
	siz.u32(0xFFFFFFFF) // XTsiz
	siz.u32(0xFFFFFFFF) // YTsiz
	siz.u32(0)          // XTOsiz
	siz.u32(0)          // YTOsiz
	siz.u16(1)          // Csiz
	siz.u8(7)           // 8-bit unsigned
	siz.u8(1)           // XRsiz
	siz.u8(1)           // YRsiz
	m.segment(mSIZ, siz.out)

	var cod markers
	cod.u8(0)  // Scod
	cod.u8(0)  // progression
	cod.u16(1) // layers
	cod.u8(0)  // MCT
	cod.u8(0)  // levels
	cod.u8(2)  // xcb
	cod.u8(2)  // ycb
	cod.u8(0)  // cbStyle
	cod.u8(1)  // reversible
	m.segment(mCOD, cod.out)

	var qcd markers
	qcd.u8(2 << 5) // reversible, guard=2
	qcd.u8(8 << 3)
	m.segment(mQCD, qcd.out)

	m.writeTilePart(0, []byte{0x00})
	m.out = binary.BigEndian.AppendUint16(m.out, mEOC)

	if _, err := Decode(bytes.NewReader(m.out)); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("Decode(overflowing dimensions) = %v, want ErrLimitExceeded", err)
	}
}
