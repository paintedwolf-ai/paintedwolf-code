package toolreach

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// operandNames covers every byte except NUL, which no argument can carry,
// plus Unicode separators, format characters and option-like words.
func operandNames() []string {
	names := []string{"wolf-🐺", "a\u2028b", "a\u00a0b", "\ufeffbom", "e\u0301", "\u202eright", "-leading",
		"--", "-n x", " leading space", "trailing space ", "a/b/../c", "x/y/", "$HOME", "`id`", "'q'", `"q"`, `\`}
	for b := 1; b < 256; b++ {
		names = append(names, "d/"+string([]byte{byte(b)})+"x")
	}
	return names
}

func shellPrintf(t *testing.T, operands []string) []string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", `printf '%s\0' `+strings.Join(operands, " "))
	cmd.Env = []string{"output=/session/out", "scratch=/session/scratch", "PATH=/usr/bin:/bin"}
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("shell refused rendered operands: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(stdout), "\x00"), "\x00")
}

func TestQuotedPathsRoundTripThroughARealShell(t *testing.T) {
	var operands, want []string
	for _, name := range operandNames() {
		for area, dir := range map[string]string{"output": "/session/out", "scratch": "/session/scratch"} {
			operands = append(operands, QuotePath("@"+area+"/"+name, nil))
			want = append(want, dir+"/"+name)
		}
		operands = append(operands, QuotePath("/abs/"+name, nil))
		want = append(want, "/abs/"+name)
	}
	if got := shellPrintf(t, operands); !slices.Equal(got, want) {
		for i := range min(len(got), len(want)) {
			if got[i] != want[i] {
				t.Fatalf("operand %d rendered %q expands to %q, want %q", i, operands[i], got[i], want[i])
			}
		}
		t.Fatalf("shell produced %d operands, want %d", len(got), len(want))
	}
}

func TestQuotedProgramWordsRoundTripThroughARealShell(t *testing.T) {
	words := operandNames()
	cmd := exec.Command("/bin/sh", "-c", QuoteProgram(append([]string{"printf", `%s\0`}, words...)))
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("shell refused the rendered program: %v", err)
	}
	got := bytes.Split(bytes.TrimSuffix(stdout, []byte{0}), []byte{0})
	if len(got) != len(words) {
		t.Fatalf("shell produced %d words, want %d", len(got), len(words))
	}
	for i, word := range words {
		if string(got[i]) != word {
			t.Fatalf("word %q came back as %q", word, got[i])
		}
	}
}

func TestPythonPathRefusesWordsOutsideASessionFolder(t *testing.T) {
	for _, word := range []string{"/abs/file", "relative/file", "$output/file", "@output//etc/passwd", "@unknown/file"} {
		if rendered, ok := PythonPath(word); ok {
			t.Errorf("PythonPath(%q) = %q, want refusal", word, rendered)
		}
	}
}

// The host interpreter shares the guest's grammar and surrogateescape
// filesystem decoding; toolhost repeats this check inside Portable Python.
func TestPythonPathsEvaluateToTheirFileInARealInterpreter(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed on this host")
	}
	names := append(operandNames(), "d/\x00x", "\xed\xa0\x80surrogate", "\xf4\x90\x80\x80over", "\U0001d11e", "\x7f\u0085")
	var code strings.Builder
	code.WriteString("import os, sys\nran, bad = 0, []\n")
	for i, name := range names {
		for _, area := range []string{"output", "scratch"} {
			expression, ok := PythonPath("@" + area + "/" + name)
			if !ok {
				t.Fatalf("no Python path for @%s/%q", area, name)
			}
			fmt.Fprintf(&code, "ran += 1\nif %s != os.path.join(os.environ['%s'], bytes.fromhex('%s').decode('utf-8', 'surrogateescape')): bad.append(%d)\n",
				expression, area, hex.EncodeToString([]byte(name)), i)
		}
	}
	code.WriteString("print(ran, bad)\n")
	cmd := exec.Command(python, "-I", "-c", code.String())
	cmd.Env = []string{"output=/session/out", "scratch=/session/scratch", "PYTHONIOENCODING=utf-8"}
	stdout, err := cmd.CombinedOutput()
	if want := fmt.Sprintf("%d []\n", 2*len(names)); err != nil || string(stdout) != want {
		t.Fatalf("interpreter result %q (%v), want %q", stdout, err, want)
	}
}
