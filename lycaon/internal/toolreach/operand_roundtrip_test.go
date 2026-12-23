package toolreach

import (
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
			operands = append(operands, QuotePath("@"+area+"/"+name, nil).String())
			want = append(want, dir+"/"+name)
		}
		operands = append(operands, QuotePath("/abs/"+name, nil).String())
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

func TestPythonPathRefusesWordsOutsideASessionFolder(t *testing.T) {
	if rendered, ok := PythonPath("$output/file"); !ok || rendered.String() != `os.path.join(os.environ["output"], "file")` {
		t.Errorf("PythonPath($output/file) = %q, %v; want accepted session output path", rendered, ok)
	}
	for _, word := range []string{"/abs/file", "relative/file", "@output//etc/passwd", "@unknown/file"} {
		if rendered, ok := PythonPath(word); ok {
			t.Errorf("PythonPath(%q) = %q, want refusal", word, rendered)
		}
	}
}
