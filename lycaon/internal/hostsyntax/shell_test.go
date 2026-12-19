package hostsyntax_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

func runShell(t *testing.T, script hostsyntax.Shell, env ...string) []string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script.String())
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"}, env...)
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("shell refused %q: %v", script, err)
	}
	return strings.Split(strings.TrimSuffix(string(stdout), "\x00"), "\x00")
}

func TestShellWordsExpandToTheirValuesInARealShell(t *testing.T) {
	names := hostileNames()
	words := append([]string{"printf", `%s\0`}, names...)
	got := runShell(t, hostsyntax.ShellCommand(words...))
	if len(got) != len(names) {
		t.Fatalf("shell produced %d words, want %d", len(got), len(names))
	}
	for i, name := range names {
		if got[i] != name {
			t.Fatalf("word %q came back as %q", name, got[i])
		}
	}
}

func TestShellVariablePathsExpandUnderTheirFolder(t *testing.T) {
	names := hostileNames()
	parts := []hostsyntax.Shell{hostsyntax.ShellWord("printf"), hostsyntax.ShellWord(`%s\0`)}
	var want []string
	for _, name := range names {
		for _, slash := range []bool{false, true} {
			parts = append(parts, hostsyntax.ShellVariablePath("output", name, slash))
			want = append(want, "/session/out/"+name+map[bool]string{true: "/"}[slash])
		}
	}
	parts = append(parts, hostsyntax.ShellVariablePath("output", "", false), hostsyntax.ShellVariablePath("output", "", true))
	want = append(want, "/session/out", "/session/out/")
	got := runShell(t, hostsyntax.ShellJoin(parts...), "output=/session/out")
	if len(got) != len(want) {
		t.Fatalf("shell produced %d words, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expansion %q, want %q", got[i], want[i])
		}
	}
}

// The program word itself runs: a path under a hostile directory name, or a
// name holding "=", must execute that file rather than assign or split.
func TestShellCommandRunsTheNamedProgram(t *testing.T) {
	base := t.TempDir()
	for _, name := range folderNames(t) {
		dir := filepath.Join(base, "p"+name)
		program := filepath.Join(dir, "x=prog")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create program folder %q: %v", dir, err)
		}
		if err := os.WriteFile(program, []byte("#!/bin/sh\nprintf '%s\\0' \"$0\" \"$@\"\n"), 0o700); err != nil {
			t.Fatalf("write program %q: %v", program, err)
		}
		for _, words := range [][]string{{program, name}, {"./x=prog", name}} {
			cmd := exec.Command("/bin/sh", "-c", hostsyntax.ShellCommand(words...).String())
			cmd.Dir, cmd.Env = dir, []string{"PATH=/usr/bin:/bin"}
			stdout, err := cmd.Output()
			if err != nil {
				t.Fatalf("%q did not run: %v", words, err)
			}
			if want := strings.Join(words, "\x00") + "\x00"; !bytes.Equal(stdout, []byte(want)) {
				t.Fatalf("%q ran as %q", words, stdout)
			}
		}
	}
}

// Host quoting keeps expansions and apostrophes literal, so they never reach
// the shell as syntax.
func TestShellCommandKeepsLiteralArgumentsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		words []string
		want  string
	}{
		{[]string{"printf", "%s", "@output/prog.stdout"}, `printf %s '@output/prog.stdout'`},
		{[]string{"printf", "%s", "$output/prog.stdout"}, `printf %s '$output/prog.stdout'`},
		{[]string{"printf", "%s", "$scratch"}, `printf %s '$scratch'`},
		{[]string{"printf", "%s", "/work/api/file.txt"}, `printf %s /work/api/file.txt`},
		{[]string{"@not-a-label/x"}, "'@not-a-label/x'"},
		{[]string{"a b"}, "'a b'"},
		{[]string{"code-rewrite", "--pattern", "$A", "--rewrite", "$B"}, `code-rewrite --pattern '$A' --rewrite '$B'`},
		{[]string{"code-rewrite", "--pattern", "f($A, 'x')"}, `code-rewrite --pattern 'f($A, '\''x'\'')'`},
	} {
		if got := hostsyntax.ShellCommand(tc.words...).String(); got != tc.want {
			t.Errorf("ShellCommand(%q) = %q, want %q", tc.words, got, tc.want)
		}
	}
}
