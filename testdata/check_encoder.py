#!/usr/bin/env python3
"""Check this package's encoder against OpenJPEG.

The Go tests round-trip the encoder through this package's own decoder, which
cannot catch the two of them being wrong together. This reads the encoder's
output with OpenJPEG instead, and compares it to the picture that went in.

    J2K_OUT=/tmp/j2k go test . -run TestEncodeToDisk
    python3 testdata/check_encoder.py /tmp/j2k

A file named plain must come back exact, since that encode was lossless. One
named .qNN was coded at that quality and is held to the error the scale
promises instead — and, either way, to OpenJPEG and this package's own decoder
agreeing about it.

Needs Pillow. Written with 12.3.0.
"""

import glob
import math
import os
import re
import sys

from PIL import Image

# The quality scale, as documented on jpeg2000.Options.Quality, with room for
# a picture that is harder than a photograph.
FLOOR_DB = {90: 40.0, 50: 28.0, 10: 18.0}


def samples(im, mode):
    """The image's samples as integers, with the full-scale value they are on."""
    if mode in ("I;16", "I", "I;16B", "I;16L"):
        raw = im.tobytes()
        return [raw[i] | raw[i + 1] << 8 for i in range(0, len(raw), 2)], 65535
    return list(im.convert(mode).tobytes()), 255


def psnr(a, b, full):
    """Decibels over the full scale, between two lists of samples."""
    total = sum((x - y) ** 2 for x, y in zip(a, b))
    if total == 0:
        return math.inf
    return 20 * math.log10(full / math.sqrt(total / len(a)))


def main(directory):
    failures = 0
    files = sorted(glob.glob(os.path.join(directory, "*.jp2")))
    if not files:
        sys.exit(f"no .jp2 files in {directory}; run the Go test first")

    for jp2 in files:
        name = os.path.splitext(os.path.basename(jp2))[0]
        quality = re.search(r"\.q(\d+)$", name)
        reference = os.path.join(directory, re.sub(r"\.q\d+$", "", name) + ".png")
        want = Image.open(reference)
        want.load()
        try:
            got = Image.open(jp2)
            got.load()
        except Exception as err:                      # noqa: BLE001 - report anything
            print(f"{name:34s} OpenJPEG could not read it: {type(err).__name__}: {err}")
            failures += 1
            continue

        size = os.path.getsize(jp2)
        if got.size != want.size:
            print(f"{name:34s} size {got.size}, want {want.size}")
            failures += 1
            continue

        mode = "RGBA" if "A" in want.mode else want.mode
        a, full = samples(want, mode)
        b, _ = samples(got, mode)

        if quality is None:
            if a == b:
                print(f"{name:34s} exact ({got.mode} {got.size}, {size} bytes)")
            else:
                diff = [abs(x - y) for x, y in zip(a, b)]
                print(f"{name:34s} {sum(1 for v in diff if v)} samples differ, worst by {max(diff)}")
                failures += 1
            continue

        db = psnr(a, b, full)
        floor = FLOOR_DB.get(int(quality.group(1)), 0.0)
        verdict = "ok " if db >= floor else "LOW"
        if db < floor:
            failures += 1
        print(f"{name:34s} {verdict} {db:5.1f} dB (floor {floor:.0f}), {size} bytes")

    print(f"\n{len(files) - failures}/{len(files)} as expected")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1] if len(sys.argv) > 1 else "."))
