//go:build !windows

package programtest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// addPlatformCorpusEntries adds the entries only POSIX filesystems hold: a line
// feed in a name, file, directory, broken and looping links, and a directory
// the reader may not list. APFS admits only valid UTF-8 names, so a name of
// other bytes is left to Linux-only tests.
func addPlatformCorpusEntries(tb testing.TB, rootDir string, m *AdversarialCorpusManifest) {
	tb.Helper()
	if err := writeCorpusFile(rootDir, "line\nbreak.txt", []byte("lf file\n")); err == nil {
		m.HasLFName = true
	}
	_ = os.Symlink("demo.c", filepath.Join(rootDir, "link_to_demo.c"))
	_ = os.Symlink("a-b", filepath.Join(rootDir, "link_to_dir"))
	_ = os.Symlink("nonexistent_target", filepath.Join(rootDir, "broken_link"))
	if err := os.Symlink(".", filepath.Join(rootDir, "loop_link")); err == nil {
		m.HasSymlinkLoop = true
	}
	// The superuser reads a mode 0000 directory.
	if os.Geteuid() == 0 {
		m.PlatformNotes = append(m.PlatformNotes, "running as euid 0; chmod 0000 directory denial skipped")
		return
	}
	denied := filepath.Join(rootDir, "denied_dir")
	testutil.FailErr(tb, "mkdir denied_dir", os.MkdirAll(denied, 0o750))
	testutil.FailErr(tb, "write denied_dir/hidden.go", writeCorpusFile(denied, "hidden.go", []byte("package denied\n")))
	testutil.FailErr(tb, "chmod denied_dir 0000", os.Chmod(denied, 0o000))
	m.DeniedDir = denied
	tb.Cleanup(func() { _ = os.Chmod(denied, 0o700) }) // #nosec G302 -- restore directory traversal for test cleanup
}
