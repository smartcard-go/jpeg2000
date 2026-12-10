package jpeg2000

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestContainerWalkUint64Overflow(t *testing.T) {
	t.Parallel()
	// 8-byte first box ("free") followed by an extended 64-bit box at pos=8
	// whose uint64 length wraps uint64(8)+length to 0. Previously this caused
	// an infinite loop (for unknown boxes) or a slice-bounds panic (for jp2c/jp2h).
	for _, boxType := range []uint32{0x66726565, boxContiguous, boxHeader} {
		buf := make([]byte, 24)
		binary.BigEndian.PutUint32(buf[0:4], 8)
		binary.BigEndian.PutUint32(buf[4:8], 0x66726565) // "free"
		binary.BigEndian.PutUint32(buf[8:12], 1)         // extended length marker
		binary.BigEndian.PutUint32(buf[12:16], boxType)
		binary.BigEndian.PutUint64(buf[16:24], 0xFFFFFFFFFFFFFFF8)

		var c container
		c.walk(buf, 0)
	}
}

func TestDecodeWithOptionsInputLimit(t *testing.T) {
	t.Parallel()
	oversized := bytes.NewReader(make([]byte, 2048))
	_, err := DecodeWithOptions(oversized, &DecodeOptions{MaxMemory: 1024})
	if !errors.Is(err, ErrUnsupported) || !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("oversized input = %v, want ErrUnsupported wrapping errors.ErrUnsupported", err)
	}
}
