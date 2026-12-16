package hostsyntax_test

import (
	"bytes"
	"github.com/lycaon/lycaon/internal/hostsyntax"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	cmd.Dir, cmd.Env = dir, []string{"LC_ALL=C.UTF-8", "PATH=/usr/bin:/bin"}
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
