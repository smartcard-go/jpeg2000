package jpeg2000

import (
	"encoding/binary"
	"testing"
)

func FuzzParseContainer(f *testing.F) {
	box := func(length uint32, typ uint32, body []byte) []byte {
		b := make([]byte, 8, 8+len(body))
		binary.BigEndian.PutUint32(b[0:], length)
		binary.BigEndian.PutUint32(b[4:], typ)
		return append(b, body...)
	}
	colour := box(15, boxColour, []byte{1, 0, 0, 0, 0, 0, 16})
	f.Add(append(box(uint32(8+len(colour)), boxHeader, colour), box(12, boxContiguous, []byte{0xFF, 0x4F, 0xFF, 0x51})...))
	f.Add(box(0, boxContiguous, []byte{0xFF, 0x4F, 0xFF, 0x51}))
	f.Add(box(1, boxContiguous, make([]byte, 16)))
	f.Add([]byte{0xFF, 0x4F, 0xFF, 0x51})

	f.Fuzz(func(t *testing.T, data []byte) {
		c := parseContainer(data)
		if len(c.codestream) > len(data) {
			t.Fatalf("a %d-byte container yielded a %d-byte codestream", len(data), len(c.codestream))
		}
	})
}
