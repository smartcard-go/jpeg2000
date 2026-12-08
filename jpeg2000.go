// Package jpeg2000 reads and writes JPEG 2000 images (ISO/IEC 15444-1), and
// registers the JP2 container and the bare codestream with the image package,
// so image.Decode reads them once the package is imported:
//
//	import _ "github.com/smartcard-go/jpeg2000"
package jpeg2000

import (
	"encoding/binary"
	"fmt"
	"image"
)

// JP2 box types (ISO/IEC 15444-1 annex I).
const (
	boxSignature  = 0x6A502020 // "jP  "
	boxContiguous = 0x6A703263 // "jp2c"
	boxHeader     = 0x6A703268 // "jp2h"
	boxColour     = 0x636F6C72 // "colr"
	boxChannelDef = 0x63646566 // "cdef"
)

// Enumerated colourspaces of the colour specification box (table I.10). sYCC is
// converted to RGB; the rest describe samples this decoder would have to
// convert as well, so it refuses them — e-sYCC among them, whose chroma has a
// range of its own and which OpenJPEG converts by a formula of its own.
const (
	csSRGB      = 16
	csGreyscale = 17
	csSYCC      = 18
)

func init() {
	// Both framings in the wild: the JP2 container's signature box, and a bare
	// codestream starting with SOC followed by SIZ.
	image.RegisterFormat("jp2", "\x00\x00\x00\x0cjP  \r\n\x87\n", Decode, DecodeConfig)
	image.RegisterFormat("j2k", "\xff\x4f\xff\x51", Decode, DecodeConfig)
}

// container is a JP2 file taken apart. A bare codestream yields one that says
// nothing, and the component count then decides.
type container struct {
	codestream    []byte
	greyscale     bool // the colour specification names greyscale
	ycc           bool // or sYCC
	haveColour    bool
	enumCS        int  // an enumerated colourspace this decoder does not know, or 0
	alpha         int  // the component carrying opacity, -1 when there is none
	premultiplied bool // and the colour components are multiplied by it
	haveCdef      bool // a channel definition box assigned the roles
}

func (c *container) check() error {
	if c.enumCS != 0 {
		return fmt.Errorf("%w: enumerated colourspace %d", ErrUnsupported, c.enumCS)
	}
	return nil
}

// A bare codestream, or one whose contiguous codestream box is missing, yields
// the input unchanged so the codestream parser reports the problem.
func parseContainer(data []byte) container {
	c := container{codestream: data, alpha: -1}
	if len(data) >= 4 && binary.BigEndian.Uint32(data) == 0xFF4FFF51 {
		return c
	}
	c.walk(data, 0)
	return c
}

// maxBoxDepth: nothing stops a file from putting a jp2h inside a jp2h all the
// way down, and a Go stack overflow is fatal rather than recoverable. A
// conforming JP2 nests it once (ISO 15444-1 annex I).
const maxBoxDepth = 8

func (c *container) walk(data []byte, depth int) {
	if depth > maxBoxDepth {
		return
	}
	for pos := 0; pos+8 <= len(data); {
		// A box length stays uint64 until it has been checked against the buffer: an int
		// is 32-bit on a 386 or arm build, where a length near 2 GiB makes pos+length
		// wrap negative and slip past the bounds check.
		length := uint64(binary.BigEndian.Uint32(data[pos:]))
		typ := binary.BigEndian.Uint32(data[pos+4:])
		body := pos + 8
		switch length {
		case 1:
			if body+8 > len(data) {
				return
			}
			length = binary.BigEndian.Uint64(data[body:])
			body += 8
		case 0:
			length = uint64(len(data) - pos)
		}
		if length < uint64(body-pos) || uint64(pos)+length > uint64(len(data)) {
			// A box that overruns the buffer: take what is there if it is the codestream,
			// otherwise give up on the container.
			if typ == boxContiguous {
				c.codestream = data[body:]
			}
			return
		}
		// length is now known to fit within the buffer, so it fits an int.
		end := pos + int(length)
		switch typ {
		case boxContiguous:
			c.codestream = data[body:end]
			return // the header boxes all precede it
		case boxHeader:
			c.walk(data[body:end], depth+1)
		case boxColour:
			c.readColour(data[body:end])
		case boxChannelDef:
			c.readChannelDef(data[body:end])
		}
		pos = end
	}
}

// Only the enumerated method of I.5.3.3 is understood; an ICC profile leaves it
// to the components.
func (c *container) readColour(b []byte) {
	if len(b) < 7 || b[0] != 1 {
		return
	}
	switch cs := int(binary.BigEndian.Uint32(b[3:])); cs {
	case csSRGB, csGreyscale, csSYCC:
		c.greyscale, c.ycc, c.haveColour = cs == csGreyscale, cs == csSYCC, true
	default:
		c.enumCS = cs
	}
}

// A channel definition box (I.5.3.6) says which component carries opacity.
func (c *container) readChannelDef(b []byte) {
	if len(b) < 2 {
		return
	}
	n := int(binary.BigEndian.Uint16(b))
	if len(b) < 2+6*n {
		return
	}
	c.haveCdef = true
	for i := range n {
		e := b[2+6*i:]
		idx := int(binary.BigEndian.Uint16(e))
		// Type 1 is opacity and type 2 opacity the colour is premultiplied by;
		// association 0 means the whole image.
		if typ := binary.BigEndian.Uint16(e[2:]); (typ == 1 || typ == 2) && binary.BigEndian.Uint16(e[4:]) == 0 {
			c.alpha, c.premultiplied = idx, typ == 2
		}
	}
}
