"""The generated parser version follows exactly the Go sources that the parser is built from."""

from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[2] / "codegen-parser-version.py"


class ParserVersionTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="parser-version-")
        self.addCleanup(temp.cleanup)
        self.sources = Path(temp.name) / "gotreesitter"
        self.out = Path(temp.name) / "generated" / "parser_version.generated.go"
        self.write("parser.go", "package gotreesitter\n")
        self.write("grammars/go.go", "package grammars\n")

    def write(self, name, text):
        path = self.sources / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")

    def generate(self, *arguments):
        return subprocess.run([sys.executable, str(SCRIPT), "--parser-dir", str(self.sources), "--out", str(self.out),
                               *arguments], capture_output=True, text=True)

    def test_a_missing_file_is_stale_until_it_is_generated(self):
        missing = self.generate("--check")
        self.assertEqual(missing.returncode, 1, missing.stderr)
        self.assertIn("does not exist", missing.stderr)
        self.assertFalse(self.out.exists())
        self.assertEqual(self.generate().returncode, 0)
        self.assertEqual(self.generate("--check").returncode, 0)

    def test_only_sources_of_the_parser_make_the_file_stale(self):
        self.assertEqual(self.generate().returncode, 0)
        for name in ("parser_test.go", "testdata/sample.go", "cmd/tool/main.go", "roottest/root.go", ".cache/copy.go", "notes.md"):
            self.write(name, "package other\n")
        self.assertEqual(self.generate("--check").returncode, 0)

        (self.sources / "grammars" / "go.go").rename(self.sources / "grammars" / "golang.go")
        renamed = self.generate("--check")
        self.assertEqual(renamed.returncode, 1, renamed.stderr)
        self.assertIn("out of date", renamed.stderr)

    def test_a_tree_without_sources_generates_nothing(self):
        for name in ("parser.go", "grammars/go.go"):
            (self.sources / name).unlink()
        empty = self.generate()
        self.assertNotEqual(empty.returncode, 0)
        self.assertIn("no non-test Go files found", empty.stderr)
        self.assertFalse(self.out.exists())


if __name__ == "__main__":
    unittest.main()
