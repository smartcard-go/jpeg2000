# jpeg2000

[![ci](https://github.com/smartcard-go/jpeg2000/actions/workflows/ci.yaml/badge.svg)](https://github.com/smartcard-go/jpeg2000/actions/workflows/ci.yaml)
[![Go Reference](https://pkg.go.dev/badge/github.com/smartcard-go/jpeg2000.svg)](https://pkg.go.dev/github.com/smartcard-go/jpeg2000)

A JPEG 2000 decoder and encoder in pure Go, with no dependencies. Neither the
standard library nor `golang.org/x/image` reads the format, which identity
documents use for their facial images: INCITS 385 and ICAO 9303 permit both
JPEG and JPEG 2000.

Importing the package registers the JP2 container and the bare codestream with
the `image` package, so `image.Decode` reads them:

```go
import _ "github.com/smartcard-go/jpeg2000"
```

`Decode`, `DecodeConfig` and `Encode` are there to call directly as well, and
`DecodeWithOptions` to decode under a memory budget of the caller's choosing.

It began as the reader of the facial images on PIV cards, which SP 800-76-2
has in JPEG 2000, and is used so in
[`piv`](https://github.com/smartcard-go/piv).

## What it decodes

Enough of ISO/IEC 15444-1 to read the images that turn up on identity documents
and in the wild generally: the JP2 container and the bare codestream, both
wavelets (the reversible 5/3 and the irreversible 9/7), both component
transforms, any number of decomposition levels, quality layers, tiles, precincts
and code-block sizes, all five progression orders and changes between them,
arbitrary component counts, subsampled components, bit depths up to 32, regions
of interest, and every code-block style: the arithmetic-coder bypass,
termination on every coding pass, and the vertically-causal, reset,
predictable-termination and segmentation-symbol styles, alone or together.

A greyscale image decodes to `image.Gray`, a colour one to `image.RGBA`, and
either with an opacity channel to `image.NRGBA` — or to `image.RGBA` when the
colour is premultiplied by it; components deeper than eight bits keep sixteen,
in `image.Gray16`, `image.RGBA64` and `image.NRGBA64`. The JP2 channel
definition box says which component carries opacity, and whether the colour is
premultiplied; without one, a component past the colour ones is taken to be
straight opacity.

Colour in sYCC comes back as RGB, by the inverse of BT.601 at full range with
the rounding of OpenJPEG's `opj_decompress`, each chroma sample repeated over
the luma samples it was subsampled from. That is colour the JP2 header names
sYCC and, as `opj_decompress` has it, three components sampled 4:2:0 or 4:2:2
where nothing names a colourspace, as in a bare codestream. Other subsampled
components are repeated over the reference grid as they are, and the picture
is the size of the grid even when every component is subsampled, where
OpenJPEG gives it at the components' size.

## What it writes

`Encode` writes a JP2 with five decomposition levels, 64 by 64 code-blocks, one
quality layer and one tile. Anything the `image` package can hand it becomes a
JPEG 2000 file — a JPEG or a PNG through `image.Decode`, or a picture built in
memory: a greyscale image as one component, a colour one as three, transparency
as a fourth the JP2 header names as opacity — premultiplied into the colour if
the picture was, as an `image.RGBA` is — and components deeper than eight bits
at sixteen.

By default it is lossless, over the reversible 5/3 wavelet and the reversible
colour transform, which is the useful default for conversion: the source has
usually been through a lossy codec already, and there is nothing to gain by
throwing away more. It is not the compact one, though — a photograph is smaller
as JPEG than as lossless JPEG 2000 — so `Options.Quality` takes the irreversible
9/7 wavelet and the scalar quantization that goes with it, with the step of each
subband set from the energy its basis function puts into the picture. That is
measured rather than tabulated: the norms come out of the very inverse transform
the decoder runs.

`Options.Quality` runs from 1 (small and coarse) to 100 (large and close to the
original), calibrated on the error rather than on a file size: the quantization
steps halve every sixteen points, which on an ordinary photograph comes out at
about

| quality | PSNR  |
|---------|-------|
| 100     | 53 dB |
| 75      | 49 dB |
| 50      | 43 dB |
| 25      | 38 dB |
| 1       | 29 dB |

A picture with more detail in it falls away faster than that, and one with less
falls away slower. What any of it costs in bytes depends on the picture too: a
file size is not something an encoder can hit without coding the image twice,
and this one codes it once. The top of the scale is not the economical end — a
lossless encode of the same picture is often smaller than a quality of 90 or
more, and exact, because the irreversible wavelet spends bits on a precision
that quantization is then asked to take back.

## What it refuses

Packed packet headers (PPM/PPT), more than 32 progression order changes in a
tile, and the enumerated colourspaces beyond sRGB, greyscale and sYCC — CMYK
and e-sYCC among them, whose samples would need converting. Each comes back as
an error wrapping `ErrUnsupported` rather than a plausible but wrong picture.

So does a picture that would take more memory than `DecodeOptions.MaxMemory`
allows: `DefaultMaxMemory`, 256 MiB, for `Decode` and `image.Decode`. A JPEG
2000 header is a hundred-odd bytes however large the image it describes, and it
often comes from somewhere untrusted, so the decoder works out what the header
commits it to, and refuses, before allocating any of it.

What decoding holds is four bytes for every sample of every component (eight
for a component deeper than sixteen bits), the picture it returns (one to
eight bytes a pixel), the precincts and code-blocks of every tile, and — one
tile at a time — the transform planes of one of its components, about five
bytes a sample. A colour picture comes to some 21 bytes a pixel, so the
default takes a 12-megapixel photograph or a 4K digital cinema frame;
`DecodeWithOptions` takes another budget. The input, and the coded data copied
out of it, come on top. `DecodeConfig` reports a picture's size whatever it is,
and reads no further than the codestream's first tile-part.

The geometry is counted across the tiles rather than one tile at a time
because a tile-part costs fourteen bytes and can name every one of up to
16384 components; and the packet walk takes in only the resolutions that have
precincts, so that each of its steps reads at least a byte of the file.

## Fidelity

Both directions are checked against OpenJPEG, through the corpus in `testdata`
that `testdata/generate.py` rebuilds. Reading, on the reversible 5/3 path — the
lossless one, and the one identity documents use — agrees sample for sample,
including on the facial image of the NIST reference card; on the irreversible
9/7 path the two differ by up to one eight-bit step, both working in
single-precision float but rounding at different points along the way, and by
up to two in sYCC, whose conversion can carry a step in the chroma further.
Writing is checked the other way about: OpenJPEG reads back exactly the picture
that went in. The sYCC conversion rounds each product before it sums them, as
OpenJPEG's C does: on arm64, where Go may fuse a multiply and an add into one
instruction, that is what keeps the two agreeing at a truncation.

## Development

```
make vet        # go vet, for each platform
make test       # go test -race
make fuzz       # every fuzz target; FUZZTIME=10m for longer
make lint       # golangci-lint
make tidy       # go mod tidy, for the library and for the tools
make release    # tag the next version on main and push it; BUMP=minor to choose
```

The decoder takes whatever a file holds, so each parser is fuzzed: `make fuzz`
before changing one. `testdata/generate.py` rebuilds the corpus with OpenJPEG.
