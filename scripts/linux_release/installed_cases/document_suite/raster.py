"""Qualify the pinned language models, configured host OCR and raster geometry."""
from __future__ import annotations

import csv
import hashlib
import io
from pathlib import Path
import re
import shutil
import struct
import tempfile
import unicodedata

from ..process import run
from .rasters.generate import LANGUAGES, expected_variants
from .recovery import expect_png_rejection, png
from .turn import submit


BOX_COLUMNS = ("left", "top", "width", "height")
TSV_HEADER = "level page_num block_num par_num line_num word_num left top width height conf text".split()
INPUTS = Path(__file__).with_name("rasters")


def norm(text):
    return "".join(c for c in unicodedata.normalize("NFKC", text).casefold() if c.isalnum())


def language_profile(diagnostic):
    match = re.search(rb"\(languages: ([a-z_]+(?:\+[a-z_]+)*)\)", diagnostic)
    if not match:
        raise ValueError("installed OCR diagnostic did not identify its recognition profile")
    languages = match[1].decode("ascii").split("+")
    if len(languages) != len(set(languages)) or set(languages) != LANGUAGES.keys():
        raise ValueError(f"installed OCR languages differ from the available qualification fixtures: {languages}")
    return "+".join(languages)


def host_pgm(pgm, width, height):
    # Match the installed host's bounded integer nearest-neighbour enlargement.
    scale = min(4, (1200 + max(width, height) - 1) // max(width, height))
    header = f"P5\n{width} {height}\n255\n".encode()
    if not pgm.startswith(header) or len(pgm) != len(header) + width * height:
        raise ValueError("fixture decoder returned unexpected grayscale dimensions")
    data = memoryview(pgm)[len(header):]
    if scale == 1:
        return pgm, width, height
    width_out, height_out = width * scale, height * scale
    result = bytearray(f"P5\n{width_out} {height_out}\n255\n".encode())
    for start in range(0, len(data), width):
        line = bytearray(width_out)
        for offset in range(scale):
            line[offset::scale] = data[start:start + width]
        result.extend(line * scale)
    return bytes(result), width_out, height_out


def recognize(binding, pgm, size, language):
    with tempfile.TemporaryDirectory(prefix="pw-ocr-geometry-") as directory:
        path = Path(directory) / "input.pgm"
        path.write_bytes(pgm)
        result = run(binding, "ocr-observer", [str(path), "stdout", "--tessdata-dir",
            str(Path(binding["install_root"]) / "engine-root/ocr/tessdata"), "--psm", "1", "-l", language,
            "-c", "min_orientation_margin=1", "-c", "tessedit_create_tsv=1", "-c", "tessedit_create_txt=0"], timeout=45)
    if result["exit_code"] or result["timed_out"] or result["output_limit"]:
        raise ValueError(f"sealed OCR geometry observer failed for {language}")
    reader = csv.DictReader(io.StringIO(result["stdout"].decode()), delimiter="\t", quoting=csv.QUOTE_NONE)
    if reader.fieldnames != TSV_HEADER:
        raise ValueError("OCR returned an unexpected TSV header")
    words = []
    for item in reader:
        if item["level"] == "5":
            x, y, w, h = (int(item[key]) for key in BOX_COLUMNS)
            confidence = float(item["conf"])
            if not (0 <= x < x+w <= size[0] and 0 <= y < y+h <= size[1] and 0 <= confidence <= 100):
                raise ValueError("OCR returned invalid geometry or word confidence")
            words.append({"text": item["text"], "box": [x, y, w, h], "confidence": confidence})
    return {"language": language, "words": words, "text": " ".join(word["text"] for word in words)}


def read_image(turn, provider, path, size):
    facts, result = submit(turn, provider, "view_image", {"path": path.name})
    text = result.get("text", "")
    valid = (facts["idle"] and facts["outcome"] == "completed" and result.get("format") == "png"
             and (result.get("width"), result.get("height")) == size and not result.get("screening_gap")
             and isinstance(text, str))
    return dict(facts, passed=valid, text=text if isinstance(text, str) else "",
                width=result.get("width"), height=result.get("height"),
                screening_gap=result.get("screening_gap"))


def observe_raster(path, language, combined, turn, provider, binding, decode):
    raw = path.read_bytes()
    size = struct.unpack(">II", raw[16:24])
    host = read_image(turn, provider, path, size)
    pgm = decode(raw)
    expected = LANGUAGES[language]
    single = recognize(binding, pgm, size, language)
    exact = norm(expected) in norm(host["text"])
    model_read = bool(single["words"]) and norm(expected) in norm(single["text"])
    report = {"fixture": path.name, "sha256": hashlib.sha256(raw).hexdigest(), "host": host,
              "single_model": single, "model_read_expected": model_read, "host_read_expected": exact}
    if path.stem.startswith("language-"):
        enlarged, width, height = host_pgm(pgm, *size)
        profile = recognize(binding, enlarged, (width, height), combined)
        configured = bool(norm(host["text"])) and norm(host["text"]) == norm(profile["text"])
        report.update(configured_model=profile, host_matches_configured_model=configured)
        report["passed"] = host["passed"] and model_read and configured
    else:
        report["passed"] = host["passed"] and model_read and exact
    return report


EXPECTED_FIXTURES = (
    [f"{label}.png" for label, _ in expected_variants()]
    + ["blank.png", "truncated.png", "empty.png", "wide.png", "recovery"]
)


def verify(turn, provider, binding, combined, cases, decode):
    variants = expected_variants()
    for label, lang in variants:
        path = turn.workspace / (label + ".png")
        shutil.copyfile(INPUTS / path.name, path)
        cases.append(observe_raster(path, lang, combined, turn, provider, binding, decode))
    blank = turn.workspace / "blank.png"
    blank.write_bytes(png(400, 200))
    empty = read_image(turn, provider, blank, (400, 200))
    cases.append(dict(empty, fixture=blank.name, passed=empty["passed"] and not empty["text"].strip()))
    for name, raw, code in [("truncated.png", bytes.fromhex("89504e470d0a1a0a"), "IMAGE_CORRUPTED"),
                            ("empty.png", b"", "IMAGE_CORRUPTED"),
                            ("wide.png", png(4097, 1), "IMAGE_DIMENSIONS_EXCEEDED")]:
        (turn.workspace / name).write_bytes(raw)
        cases.append(dict(expect_png_rejection(turn, provider, name, code), fixture=name))
    path = turn.workspace / "rotation-0.png"
    recovery = read_image(turn, provider, path, struct.unpack(">II", path.read_bytes()[16:24]))
    cases.append(dict(recovery, fixture="recovery", passed=recovery["passed"] and norm(LANGUAGES["eng"]) in norm(recovery["text"])))
