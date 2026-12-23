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

// gnuStat finds GNU coreutils stat, which some systems install as gnustat
// beside another implementation.
func gnuStat(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"gnustat", "stat"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		version, _ := exec.Command(path, "--version").Output()
		if bytes.Contains(version, []byte("GNU coreutils")) {
			return path
		}
	}
	missingConsumer(t, "GNU stat", exec.ErrNotFound)
	return ""
}

// Names GNU stat can be asked about are file names: no NUL or "/". Its
// classification of format characters follows the installed glibc tables,
// which this corpus does not exceed.
func TestGNUShellEscapeMatchesGNUStat(t *testing.T) {
	stat := gnuStat(t)
	bash := requireProgram(t, "bash")
	dir := t.TempDir()
	var names []string
	for _, name := range hostileNames() {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatalf("create %q: %v", name, err)
		}
		names = append(names, name)
	}
	cmd := exec.Command(stat, append([]string{"-c", "%N", "--"}, names...)...)
	// Releases before 9.12 quote every name unless the style is named.
	cmd.Dir, cmd.Env = dir, []string{"LC_ALL=C.UTF-8", "QUOTING_STYLE=shell-escape", "PATH=/usr/bin:/bin"}
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("GNU stat failed: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(stdout), "\n"), "\n")
	if len(lines) != len(names) {
		t.Fatalf("GNU stat printed %d names, want %d", len(lines), len(names))
	}
	var script strings.Builder
	script.WriteString("printf '%s\\0'")
	for i, name := range names {
		if got := hostsyntax.GNUShellEscape(name); got != lines[i] {
			t.Errorf("name %q: encoded %q, GNU stat %q", name, got, lines[i])
		}
		script.WriteString(" " + hostsyntax.GNUShellEscape(name))
	}
	// The quoted form is shell input: bash reads every name back.
	out, err := exec.Command(bash, "-c", script.String()).Output()
	if err != nil {
		t.Fatalf("bash refused the quoted names: %v", err)
	}
	if got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); strings.Join(got, "\x00") != strings.Join(names, "\x00") {
		t.Fatalf("bash read the quoted names back differently")
	}
}

// GNU diff writes each recursive comparison's command as a header, quoting
// option values in the shell style.
func TestGNUShellQuoteMatchesGNUDiffHeaders(t *testing.T) {
	diff := requireProgram(t, "diff")
	if version, _ := exec.Command(diff, "--version").Output(); !bytes.Contains(version, []byte("GNU diffutils")) {
		missingConsumer(t, "GNU diff", exec.ErrNotFound)
	}
	dir := t.TempDir()
	for side, body := range map[string]string{"a": "1\n", "b": "2\n"} {
		if err := os.MkdirAll(filepath.Join(dir, side), 0o700); err != nil {
			t.Fatalf("create %s: %v", side, err)
		}
		if err := os.WriteFile(filepath.Join(dir, side, "f"), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s/f: %v", side, err)
		}
	}
	args := []string{"-r"}
	header := []string{"diff", "-r"}
	for _, name := range append(hostileNames(), "", "{", "}", "#x", "~x", "x#", "x~") {
		args = append(args, "-x", name)
		header = append(header, "-x", hostsyntax.GNUShellQuote(name))
	}
	cmd := exec.Command(diff, append(args, "a", "b")...)
	cmd.Dir, cmd.Env = dir, []string{"LC_ALL=C.UTF-8", "PATH=/usr/bin:/bin"}
	out, _ := cmd.Output() // diff exits 1 when the files differ
	want := strings.Join(append(header, "a/f", "b/f"), " ") + "\n"
	// The header holds quoted newlines, so it is compared as a prefix.
	if !bytes.HasPrefix(out, []byte(want)) {
		t.Fatalf("GNU diff header differs from the encoder:\n diff %q\n enc  %q", out[:min(len(out), len(want))], want)
	}
}
