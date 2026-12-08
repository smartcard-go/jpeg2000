"""OpenJPEG's encoder and decoder, called directly.

Pillow encodes through OpenJPEG but passes on only some of its settings: not
the code-block style, a component's subsampling or the image offset. This
drives the libopenjp2 that Pillow bundles through ctypes for those, so the
corpus still comes from the reference implementation.

The structure offsets below are those of OpenJPEG 2.5 built for a 64-bit
platform, checked against what opj_set_default_encoder_parameters writes.
"""

import ctypes
import ctypes.util
import glob
import os
import struct

import PIL


def _load():
    bundled = os.path.join(os.path.dirname(PIL.__file__), os.pardir, "pillow.libs", "libopenjp2*")
    for path in glob.glob(bundled) or [ctypes.util.find_library("openjp2")]:
        if path:
            return ctypes.CDLL(path)
    raise OSError("libopenjp2 not found")


_lib = _load()
_lib.opj_version.restype = ctypes.c_char_p
if not _lib.opj_version().startswith(b"2.5"):
    raise OSError(f"OpenJPEG {_lib.opj_version().decode()}: the offsets here are for 2.5")
if ctypes.sizeof(ctypes.c_void_p) != 8:
    raise OSError("the offsets here are for a 64-bit build")

_P = ctypes.c_void_p
for _name, _res, _args in [
    ("opj_image_create", _P, [ctypes.c_uint32, _P, ctypes.c_int]),
    ("opj_create_compress", _P, [ctypes.c_int]),
    ("opj_create_decompress", _P, [ctypes.c_int]),
    ("opj_stream_create_default_file_stream", _P, [ctypes.c_char_p, ctypes.c_int]),
    ("opj_set_default_encoder_parameters", None, [_P]),
    ("opj_set_default_decoder_parameters", None, [_P]),
    ("opj_setup_encoder", ctypes.c_int, [_P, _P, _P]),
    ("opj_setup_decoder", ctypes.c_int, [_P, _P]),
    ("opj_start_compress", ctypes.c_int, [_P, _P, _P]),
    ("opj_encode", ctypes.c_int, [_P, _P]),
    ("opj_end_compress", ctypes.c_int, [_P, _P]),
    ("opj_read_header", ctypes.c_int, [_P, _P, _P]),
    ("opj_decode", ctypes.c_int, [_P, _P, _P]),
    ("opj_end_decompress", ctypes.c_int, [_P, _P]),
    ("opj_stream_destroy", None, [_P]),
    ("opj_destroy_codec", None, [_P]),
    ("opj_image_destroy", None, [_P]),
]:
    getattr(_lib, _name).restype = _res
    getattr(_lib, _name).argtypes = _args

PROGRESSIONS = {"LRCP": 0, "RLCP": 1, "RPCL": 2, "PCRL": 3, "CPRL": 4}

# opj_cparameters_t
_TILE_ON, _TX0, _TY0, _TDX, _TDY, _DISTO_ALLOC = 0, 4, 8, 12, 16, 20
_CSTY, _PROG = 48, 52
_NUMLAYERS, _RATES = 4796, 4800
_NUMRES, _CBW, _CBH, _MODE, _IRREVERSIBLE = 5600, 5604, 5608, 5612, 5616
_RES_SPEC, _PRCW, _PRCH = 5628, 5632, 5764
_PARAMS_SIZE = 20000  # comfortably more than either parameter structure

# opj_image_t is x0, y0, x1, y1, numcomps, color_space, then the component array;
# each opj_image_comp_t is 64 bytes with dx, dy, w, h, x0, y0 first and the
# samples at 48.
_COMPS, _COMP_SIZE, _COMP_DATA = 24, 64, 48


def _ceil_div(a, b):
    return -(-a // b)


def _comp(image, i):
    base = ctypes.c_void_p.from_address(image + _COMPS).value
    return base + _COMP_SIZE * i


def encode(path, comps, x0=0, y0=0, resolutions=6, codeblock=(64, 64), mode=0,
           irreversible=False, progression="LRCP", precincts=None, tile=None, rates=(0,)):
    """Write a bare codestream. comps is one (dx, dy, rows) per component, the rows
    covering the component's own grid from ceil(x0/dx), ceil(y0/dy); the first
    component is taken to be sampled at every point of the reference grid.
    precincts lists (width, height) from the highest resolution down, as
    opj_compress -c does; tile is (width, height, x0, y0); a rate of 0 is
    lossless."""
    parms = ctypes.create_string_buffer(36 * len(comps))
    for i, (dx, dy, rows) in enumerate(comps):
        struct.pack_into("<9I", parms, 36 * i, dx, dy, len(rows[0]), len(rows),
                         _ceil_div(x0, dx), _ceil_div(y0, dy), 8, 8, 0)
    image = _lib.opj_image_create(len(comps), parms, 1)
    _, _, rows0 = comps[0]
    ctypes.memmove(image, struct.pack("<4I", x0, y0, x0 + len(rows0[0]), y0 + len(rows0)), 16)
    for i, (_, _, rows) in enumerate(comps):
        samples = [v for row in rows for v in row]
        data = ctypes.c_void_p.from_address(_comp(image, i) + _COMP_DATA).value
        ctypes.memmove(data, struct.pack(f"<{len(samples)}i", *samples), 4 * len(samples))

    p = ctypes.create_string_buffer(_PARAMS_SIZE)
    _lib.opj_set_default_encoder_parameters(p)
    fields = {_DISTO_ALLOC: 1, _NUMLAYERS: len(rates), _NUMRES: resolutions,
              _CBW: codeblock[0], _CBH: codeblock[1], _MODE: mode,
              _IRREVERSIBLE: int(irreversible), _PROG: PROGRESSIONS[progression]}
    if precincts:
        fields.update({_CSTY: 1, _RES_SPEC: len(precincts)})
        for k, (w, h) in enumerate(precincts):
            fields.update({_PRCW + 4 * k: w, _PRCH + 4 * k: h})
    if tile:
        fields.update({_TILE_ON: 1, _TDX: tile[0], _TDY: tile[1], _TX0: tile[2], _TY0: tile[3]})
    for offset, value in fields.items():
        struct.pack_into("<i", p, offset, value)
    for k, rate in enumerate(rates):
        struct.pack_into("<f", p, _RATES + 4 * k, rate)

    codec = _lib.opj_create_compress(0)  # OPJ_CODEC_J2K
    stream = None
    try:
        if not _lib.opj_setup_encoder(codec, p, image):
            raise ValueError(f"{path}: OpenJPEG refused the settings")
        stream = _lib.opj_stream_create_default_file_stream(path.encode(), 0)
        if not (_lib.opj_start_compress(codec, image, stream) and _lib.opj_encode(codec, stream)
                and _lib.opj_end_compress(codec, stream)):
            raise ValueError(f"{path}: OpenJPEG could not encode it")
    finally:
        if stream:
            _lib.opj_stream_destroy(stream)
        _lib.opj_destroy_codec(codec)
        _lib.opj_image_destroy(image)


def decode(path):
    """Read a bare codestream: the image area on the reference grid, and one
    (dx, dy, x0, y0, rows) per component on its own grid."""
    p = ctypes.create_string_buffer(_PARAMS_SIZE)
    _lib.opj_set_default_decoder_parameters(p)
    codec = _lib.opj_create_decompress(0)
    stream = _lib.opj_stream_create_default_file_stream(path.encode(), 1)
    image = ctypes.c_void_p()
    try:
        if not (_lib.opj_setup_decoder(codec, p) and _lib.opj_read_header(stream, codec, ctypes.byref(image))
                and _lib.opj_decode(codec, stream, image) and _lib.opj_end_decompress(codec, stream)):
            raise ValueError(f"{path}: OpenJPEG could not decode it")
        x0, y0, x1, y1, n = struct.unpack("<5I", ctypes.string_at(image.value, 20))
        comps = []
        for i in range(n):
            c = _comp(image.value, i)
            dx, dy, w, h, cx0, cy0 = struct.unpack("<6I", ctypes.string_at(c, 24))
            data = ctypes.c_void_p.from_address(c + _COMP_DATA).value
            samples = struct.unpack(f"<{w * h}i", ctypes.string_at(data, 4 * w * h))
            comps.append((dx, dy, cx0, cy0, [list(samples[r * w:(r + 1) * w]) for r in range(h)]))
        return (x0, y0, x1, y1), comps
    finally:
        if image:
            _lib.opj_image_destroy(image)
        _lib.opj_stream_destroy(stream)
        _lib.opj_destroy_codec(codec)
