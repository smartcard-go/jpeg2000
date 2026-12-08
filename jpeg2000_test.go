package jpeg2000_test

import (
	"bytes"
	"errors"
	"image"
	"testing"

	_ "github.com/smartcard-go/jpeg2000"
)

func TestImportRegistersTheFormat(t *testing.T) {
	jp2 := append([]byte{0x00, 0x00, 0x00, 0x0C, 'j', 'P', ' ', ' ', 0x0D, 0x0A, 0x87, 0x0A},
		make([]byte, 32)...)

	_, _, err := image.Decode(bytes.NewReader(jp2))
	if err == nil {
		t.Fatal("decoded a truncated JPEG 2000 image")
	}
	if errors.Is(err, image.ErrFormat) {
		t.Error("image.ErrFormat: importing this package did not register the decoder")
	}
}
