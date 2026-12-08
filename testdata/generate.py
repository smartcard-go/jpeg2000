#!/usr/bin/env python3
"""Regenerate the JPEG 2000 test corpus and its golden images.

Every input here is written by OpenJPEG — through Pillow, through openjpeg.py
beside this for the settings Pillow does not pass on, or through opj_compress
for the few neither reaches — and every golden image is what OpenJPEG decodes
that input back to. The decoder in this package must agree with it: exactly
for the reversible 5/3 wavelet, and to within a bit for the irreversible 9/7
one, where OpenJPEG works in single-precision float and this decoder in
double.

    python3 generate.py

check_encoder.py, beside this, is the other direction: OpenJPEG reading what
this package writes. So is vsc_written.j2k, the encoder's output under the
vertically causal code-block style, which this script checks OpenJPEG reads
back exactly; the encoder test pins it, and rewrites it with

    go test -run TestEncodeVerticallyCausal -update

Needs Pillow, and OpenJPEG's opj_compress and opj_decompress on the path.
Written with Pillow 12.3.0, which bundles OpenJPEG 2.5.4, and the tools of
OpenJPEG 2.5.0.
"""

import math
import os
import subprocess
import tempfile

from PIL import Image

import openjpeg

HERE = os.path.dirname(os.path.abspath(__file__))


def picture(w, h):
    """A small picture with gradients, a flat block and hard edges: enough
    structure to put coefficients in every subband."""
    im = Image.new("RGB", (w, h))
    px = im.load()
    for y in range(h):
        for x in range(w):
            r = int(127 + 120 * math.sin(x / 6.0))
            g = int(127 + 120 * math.cos(y / 5.0))
            b = (x * 7 + y * 11) % 256
            if w // 5 <= x < w // 2 and h // 6 <= y < h // 2:
                r, g, b = 255, 255, 0
            px[x, y] = (r, g, b)
    return im


def channels(im):
    """A picture as openjpeg.encode takes it: a component per band, each sampled at
    every point of the grid."""
    px = im.load()
    w, h = im.size
    return [(1, 1, [[px[x, y][c] for x in range(w)] for y in range(h)]) for c in range(len(im.getbands()))]


def subsampled(im, x0, y0, factors):
    """A picture as openjpeg.encode takes it, placed at x0, y0 on the reference
    grid, with a component per band sampled at its own spacing."""
    w, h = im.size
    px = im.load()
    comps = []
    for c, (dx, dy) in enumerate(factors):
        xs = range(-(-x0 // dx), -(-(x0 + w) // dx))
        ys = range(-(-y0 // dy), -(-(y0 + h) // dy))
        comps.append((dx, dy, [[px[min(x * dx - x0, w - 1), min(y * dy - y0, h - 1)][c] for x in xs] for y in ys]))
    return comps


def golden_subsampled(path):
    """OpenJPEG's decode of components sampled differently, put on the reference
    grid as this package does: each sample repeated over the points it stands
    for, and a point before a component's first sample given that one. (Pillow
    takes three such components to be YCbCr and converts them; opj_decompress
    guesses the same, but converts only 4:2:0 and 4:2:2, and leaves these as
    they are.)"""
    (x0, y0, x1, y1), comps = openjpeg.decode(path)
    out = Image.new("RGB", (x1 - x0, y1 - y0))
    px = out.load()
    for y in range(y0, y1):
        for x in range(x0, x1):
            px[x - x0, y - y0] = tuple(
                rows[min(max(y // dy, cy0), cy0 + len(rows) - 1) - cy0][min(max(x // dx, cx0), cx0 + len(rows[0]) - 1) - cx0]
                for dx, dy, cx0, cy0, rows in comps)
    out.save(os.path.splitext(path)[0] + ".png")
    print(f"{os.path.basename(path):24s} {os.path.getsize(path):6d} bytes  RGB {out.size}")


def golden(path, mode):
    """Decode an input through OpenJPEG and keep the picture beside it as PNG."""
    back = Image.open(path)
    back.load()
    back.convert(mode).save(os.path.splitext(path)[0] + ".png")
    print(f"{os.path.basename(path):24s} {os.path.getsize(path):6d} bytes  {back.mode} {back.size}")


def ycbcr(im, dx, dy):
    """A picture as raw samples for opj_compress -F: Y, Cb and Cr by BT.601 at
    full range, as sYCC has them, each a plane of its own, and the chroma
    averaged over blocks of dx by dy."""
    w, h = im.size
    px = im.load()

    def plane(f, sx, sy):
        out = bytearray()
        for y in range(0, h, sy):
            for x in range(0, w, sx):
                block = [f(*px[i, j]) for j in range(y, min(y + sy, h)) for i in range(x, min(x + sx, w))]
                out.append(max(0, min(255, round(sum(block) / len(block)))))
        return bytes(out)

    return (plane(lambda r, g, b: 0.299 * r + 0.587 * g + 0.114 * b, 1, 1)
            + plane(lambda r, g, b: 128 - 0.168736 * r - 0.331264 * g + 0.5 * b, dx, dy)
            + plane(lambda r, g, b: 128 + 0.5 * r - 0.418688 * g - 0.081312 * b, dx, dy))


def opj(name, source, *options):
    """Write a picture — a Pillow image, or raw samples that -F among the options
    describes — with opj_compress under the options given, and keep beside it
    what opj_decompress makes of it, as PNG:

        opj_compress -i picture.ppm|picture.raw -o NAME OPTIONS...
        opj_decompress -i NAME -o NAME.png
    """
    path = os.path.join(HERE, name)
    with tempfile.TemporaryDirectory() as tmp:
        if isinstance(source, bytes):
            picture_file = os.path.join(tmp, "picture.raw")
            with open(picture_file, "wb") as f:
                f.write(source)
        else:
            picture_file = os.path.join(tmp, "picture.ppm")
            source.save(picture_file)
        subprocess.run(["opj_compress", "-i", picture_file, "-o", path, *options], check=True, capture_output=True)
    subprocess.run(["opj_decompress", "-i", path, "-o", os.path.splitext(path)[0] + ".png"],
                   check=True, capture_output=True)
    print(f"{name:24s} {os.path.getsize(path):6d} bytes  opj_compress {' '.join(options)}")


def main():
    rgb = picture(61, 47)
    gray = rgb.convert("L")
    rgba = rgb.convert("RGBA")
    rgba.putalpha(Image.eval(gray, lambda v: 255 - v))
    big = picture(150, 130)
    odd = picture(97, 83)
    tiny = rgb.crop((0, 0, 3, 2))

    gray16 = Image.new("I;16", rgb.size)
    px = gray16.load()
    for y in range(rgb.size[1]):
        for x in range(rgb.size[0]):
            px[x, y] = (x * 1013 + y * 517) % 65536

    lossless = dict(irreversible=False, quality_mode="rates", quality_layers=[1])
    cases = [
        ("rgb_lossless.jp2", rgb, dict(mct=1, **lossless)),
        ("rgb_lossy.jp2", rgb, dict(mct=1, irreversible=True, quality_mode="rates", quality_layers=[12])),
        ("gray_lossless.jp2", gray, lossless),
        ("gray_lossy.j2k", gray, dict(irreversible=True, quality_mode="rates", quality_layers=[20])),
        ("gray16_lossless.jp2", gray16, lossless),
        ("rgba_lossless.jp2", rgba, lossless),
        ("rgb_tiled.j2k", rgb, dict(tile_size=(32, 32), **lossless)),
        ("rgb_layers.jp2", rgb, dict(irreversible=False, quality_mode="rates", quality_layers=[20, 8, 3, 1])),
        ("rgb_precincts.j2k", rgb, dict(precinct_size=(32, 32), codeblock_size=(16, 16), **lossless)),
        ("rgb_rlcp.j2k", rgb, dict(progression="RLCP", **lossless)),
        ("rgb_rpcl.j2k", rgb, dict(progression="RPCL", **lossless)),
        ("rgb_cprl.j2k", rgb, dict(progression="CPRL", **lossless)),
        ("rgb_no_levels.jp2", rgb, dict(num_resolutions=1, **lossless)),
        ("rgb_no_mct.jp2", rgb, dict(mct=0, **lossless)),
        ("rgb_tiny.jp2", tiny, lossless),
        ("rgb_everything.j2k", big, dict(mct=1, irreversible=False, tile_size=(64, 64),
                                         precinct_size=(32, 32), codeblock_size=(16, 16),
                                         progression="RLCP", quality_mode="rates",
                                         quality_layers=[6, 2, 1])),
    ]

    for name, im, opts in cases:
        path = os.path.join(HERE, name)
        im.save(path, **opts)
        golden(path, im.mode)

    # The code-block styles, which Pillow cannot ask for: the vertically causal
    # context alone, and beside the reset, predictable-termination and
    # segmentation-symbol styles.
    for name, mode in [("vsc.j2k", 0x08), ("vsc_reset_segment.j2k", 0x3A)]:
        path = os.path.join(HERE, name)
        openjpeg.encode(path, channels(rgb), resolutions=4, codeblock=(16, 16), mode=mode)
        golden(path, rgb.mode)

    # The two that cut a code-block's data into codeword segments — the
    # arithmetic-coder bypass and termination on every pass — and all six styles
    # at once (opj_compress -M 1, -M 4 and -M 63), over three layers that stop
    # short of lossless, so that segments run on from one packet into the next
    # and end partway through.
    for name, mode in [("bypass.j2k", 0x01), ("termall.j2k", 0x04), ("all_styles.j2k", 0x3F)]:
        path = os.path.join(HERE, name)
        openjpeg.encode(path, channels(odd), resolutions=4, codeblock=(16, 16), mode=mode, rates=(30, 12, 5))
        golden(path, odd.mode)

    # The coding parameters of the 2K digital cinema profile: CPRL, 32 by 32
    # code-blocks, and precincts of 256 with 128 at the lowest resolution. Long
    # enough one way for two resolutions to have several precincts, which is where
    # the order of their packets tells.
    for name, size in [("cinema_tall.j2k", (32, 520)), ("cinema_wide.j2k", (520, 32))]:
        path = os.path.join(HERE, name)
        openjpeg.encode(path, channels(picture(*size)), codeblock=(32, 32), irreversible=True,
                        progression="CPRL", precincts=[(256, 256)] * 5, rates=(12,))
        golden(path, "RGB")

    # Components on grids of their own, so that the precincts of one resolution lie
    # at different places in each, under the three orders driven by position on
    # the reference grid; then again from an offset origin, in tiles that start
    # before it.
    for progression in ["RPCL", "PCRL", "CPRL"]:
        for suffix, x0, y0, tile in [("", 0, 0, None), ("_offset", 3, 5, (32, 32, 1, 2))]:
            path = os.path.join(HERE, f"subsampled_{progression.lower()}{suffix}.j2k")
            openjpeg.encode(path, subsampled(odd, x0, y0, [(1, 1), (2, 2), (2, 1)]), x0=x0, y0=y0,
                            resolutions=4, codeblock=(8, 8), progression=progression,
                            precincts=[(16, 16), (16, 16), (8, 8), (4, 4)], tile=tile)
            golden_subsampled(path)

    # A region of interest on the first component, over three layers that stop
    # short of lossless. OpenJPEG writes the RGN marker without scaling anything
    # up, so this shows only that such a file reads as OpenJPEG reads it; the
    # scaling itself is TestRegionOfInterest's to show.
    opj("roi.j2k", odd, "-ROI", "c=0,U=10", "-n", "4", "-b", "16,16", "-r", "30,12,5")

    # Progression order changes, which OpenJPEG writes into the first tile-part's
    # header with each progression's packets in a tile-part of their own: the two
    # lowest resolutions in CPRL, the rest of the first component in LRCP and of
    # the other two in RPCL, over three layers that stop short of lossless. Then
    # CPRL over everything and LRCP over everything again, whose packets OpenJPEG
    # writes a second time and a decoder passes over.
    opj("poc.j2k", odd, "-n", "4", "-b", "16,16", "-r", "30,12,5",
        "-POC", "T1=0,0,3,2,3,CPRL/T1=2,0,3,4,1,LRCP/T1=2,1,3,4,3,RPCL")
    opj("poc_repeated.j2k", rgb, "-POC", "T1=0,0,1,6,3,CPRL/T1=0,0,1,6,3,LRCP")

    # YCbCr, which opj_compress takes raw and codes without the component
    # transform: in a JP2, whose header names it sYCC, at 4:2:0 and without
    # subsampling; and as bare codestreams at 4:2:0 and 4:2:2, which say nothing
    # and which opj_decompress takes to be sYCC all the same.
    ycc = picture(64, 48)
    for name, (dx, dy) in [("sycc420.jp2", (2, 2)), ("sycc444.jp2", (1, 1)), ("ycc420.j2k", (2, 2)), ("ycc422.j2k", (2, 1))]:
        opj(name, ycbcr(ycc, dx, dy), "-F", f"64,48,3,8,u@1x1:{dx}x{dy}:{dx}x{dy}", "-mct", "0")

    written = Image.open(os.path.join(HERE, "vsc_written.j2k"))
    written.load()
    if written.convert(rgb.mode).tobytes() != rgb.tobytes():
        raise SystemExit("vsc_written.j2k: OpenJPEG reads back a different picture")
    print("vsc_written.j2k          OpenJPEG reads back the picture that went in")

    # A colourspace this decoder refuses rather than rendering wrongly.
    Image.new("CMYK", (16, 16), (10, 200, 30, 40)).save(os.path.join(HERE, "cmyk.jp2"))
    print("cmyk.jp2")


if __name__ == "__main__":
    main()
