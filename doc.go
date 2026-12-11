// Package jpeg2000 encodes and decodes JPEG 2000 images (ISO/IEC 15444-1)
// using only the Go standard library.
//
// Importing this package registers both the JP2 box container ("jp2") and bare
// codestreams ("j2k") with the standard [image] package:
//
//	import _ "github.com/smartcard-go/jpeg2000"
//
// # Architecture
//
// Encoding and decoding follow the ISO/IEC 15444-1 pipeline across cohesive
// files:
//
//   - jpeg2000.go: JP2 box container parsing (signature, header, colour, cdef)
//     and [image.RegisterFormat] registration.
//   - codestream.go: Main and tile-part header marker parsing (SIZ, COD, COC,
//     QCD, QCC, RGN, POC, SOT, SOD, EOC) and coding-style/quantization structs.
//   - tier2.go: Packet header bitstreams, tag trees, progression-order
//     iterators (LRCP/RLCP/RPCL/PCRL/CPRL), and code-block geometry.
//   - tier1.go & mq.go: EBCOT bit-plane coding passes (significance,
//     refinement, cleanup) and MQ arithmetic coder.
//   - dwt.go: Generic 5/3 reversible and 9/7 irreversible 2D discrete wavelet
//     transforms and subband quantization norms.
//   - decode.go & encode.go: Memory-budgeted decoding ([Decode],
//     [DecodeWithOptions], [DecodeConfig]), colour transforms (RCT/ICT/sYCC),
//     and rate-controlled encoding ([Encode]).
//
// # Resource Safety
//
// [Decode] enforces [DefaultMaxMemory] (256 MiB) on both raw input size and
// pre-allocated sample/tile buffers before decoding pixels. Inputs exceeding a
// limit fail with an error matching [ErrLimitExceeded] (and [ErrUnsupported]).
package jpeg2000
