"""Test the independently rendered PDF acceptance verdict with PNG fixtures."""
import contextlib
import importlib.util
import io
import json
from pathlib import Path
import struct
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch
import zlib


def load_verifier():
    source = Path(__file__).with_name("verify-pdf-render.py")
    spec = importlib.util.spec_from_file_location("pdf_render_verifier", source)
    verifier = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(verifier)
    return verifier


def write_png(path, width, height, raw_rows, color_type=2):
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))

    header = struct.pack(">IIBBBBB", width, height, 8, color_type, 0, 0, 0)
    path.write_bytes(
        b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", header) +
        chunk(b"IDAT", zlib.compress(raw_rows)) + chunk(b"IEND", b"")
    )


def render_page(path, *, alpha=False, clipped=False, blank=False):
    size = 60
    rows = []
    for y in range(size):
        row = [0]
        for x in range(size):
            inside = 12 <= x < 48 and 12 <= y < 48
            on_border = clipped and (x, y) in ((0, 0), (size - 1, size - 1))
            color = 0 if not blank and (inside or on_border) else 255
            row.extend([color] * 3)
            if alpha:
                row.append(255)
        rows.extend(row)
    write_png(path, size, size, bytes(rows), color_type=6 if alpha else 2)


class PDFRenderQualificationTest(unittest.TestCase):
    def setUp(self):
        self.verifier = load_verifier()
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)

    def test_decodes_all_png_filters_with_known_pixels(self):
        png = self.root / "filtered.png"
        expected = bytes([10, 20, 30, 40, 50, 60])
        raw_rows = b"".join([
            b"\x00" + expected,
            bytes([1, 10, 20, 30, 30, 30, 30]),
            bytes([2, 0, 0, 0, 0, 0, 0]),
            bytes([3, 5, 10, 15, 15, 15, 15]),
            bytes([4, 0, 0, 0, 0, 0, 0]),
        ])
        write_png(png, 2, 5, raw_rows)
        self.assertEqual(self.verifier.decode_png_rgb(png), (2, 5, 3, [expected] * 5))
        write_png(png, 1, 1, b"\x05\x00\x00\x00")
        with self.assertRaisesRegex(ValueError, "unknown PNG filter"):
            self.verifier.decode_png_rgb(png)
        write_png(png, 1, 1, b"\x00\x00", color_type=0)
        with self.assertRaisesRegex(ValueError, "unsupported PNG format"):
            self.verifier.decode_png_rgb(png)

    def run_render(self, system, *, clipped=False, blank=False, pages=2, available=True):
        pdf = self.root / f"{system}.pdf"
        pdf.write_bytes(b"%PDF-1.7\nfixture\n")
        out = self.root / f"{system}-out"

        def run(args, *, check):
            self.assertTrue(check)
            if system == "Darwin":
                self.assertEqual(args[0], "swift")
                self.assertIn("import PDFKit", Path(args[1]).read_text())
            else:
                self.assertEqual(args[:4], ["pdftoppm", "-png", "-r", "150"])
            self.assertEqual(Path(args[-2]), pdf)
            prefix = Path(args[-1])
            for number in range(1, pages + 1):
                render_page(prefix.with_name(f"{prefix.name}-{number}.png"), alpha=system == "Darwin",
                            clipped=clipped and number == 1, blank=blank and number == 2)
            return subprocess.CompletedProcess(args, 0)

        argv = ["verify-pdf-render", "--pdf", str(pdf), "--out-dir", str(out)]
        with (patch.object(sys, "argv", argv),
              patch.object(self.verifier.platform, "system", lambda: system),
              patch.object(self.verifier.shutil, "which", lambda _: "pdftoppm" if available else None),
              patch.object(self.verifier.subprocess, "run", run),
              contextlib.redirect_stdout(io.StringIO())):
            self.verifier.main()
        return json.loads((out / "pdf-render-verdict.json").read_text())

    def test_native_renderer_routes_and_two_nonblank_pages(self):
        for system, renderer in (("Linux", "Poppler"), ("Darwin", "PDFKit")):
            with self.subTest(system=system):
                report = self.run_render(system)
                self.assertIn(renderer, report["renderer"])
                self.assertEqual(report["status"], "PASS")
                self.assertEqual(report["page_count"], 2)
                self.assertTrue(all(p["non_blank"] and p["zero_edge_clipping"] for p in report["pages"]))

    def test_rejects_blank_or_clipped_pages(self):
        with self.assertRaises(SystemExit) as stopped:
            self.run_render("Linux", clipped=True, blank=True)
        self.assertEqual(stopped.exception.code, 1)
        report = json.loads((self.root / "Linux-out/pdf-render-verdict.json").read_text())
        first, second = report["pages"]
        self.assertEqual(report["status"], "FAIL")
        self.assertEqual(first["edge_clip_pixels"], {"bottom": 1, "left": 1, "right": 1, "top": 1})
        self.assertTrue(first["non_blank"])
        self.assertFalse(second["non_blank"])

    def test_rejects_missing_renderer_and_wrong_page_count(self):
        with self.assertRaisesRegex(SystemExit, "pdftoppm not found"):
            self.run_render("Linux", available=False)
        with self.assertRaisesRegex(SystemExit, "expected 2 rendered pages, got 1"):
            self.run_render("Darwin", pages=1)

    def test_clears_stale_rendered_pages_before_counting(self):
        stale_dir = self.root / "Linux-out"
        stale_dir.mkdir(parents=True, exist_ok=True)
        render_page(stale_dir / "pdf-page-2.png")
        with self.assertRaisesRegex(SystemExit, "expected 2 rendered pages, got 1"):
            self.run_render("Linux", pages=1)
