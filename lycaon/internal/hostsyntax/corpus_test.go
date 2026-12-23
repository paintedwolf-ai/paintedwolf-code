package hostsyntax_test

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/hostsyntax/hostsyntaxtest"
	"github.com/lycaon/lycaon/internal/testutil/gnuref"
)

func hostileNames() []string { return hostsyntaxtest.HostileNames() }

// folderNames returns the hostile names this host's file system holds as
// folder names. A file system refuses a name it cannot represent with EILSEQ
// (APFS refuses names that are not UTF-8 and noncharacters such as U+FFFE),
// or folds it onto an earlier name's folder; any other failure fails the test.
func folderNames(t *testing.T) []string {
	t.Helper()
	probe := t.TempDir()
	var held []string
	for _, name := range hostileNames() {
		switch err := os.Mkdir(filepath.Join(probe, "p"+name), 0o700); {
		case err == nil:
			held = append(held, name)
		case errors.Is(err, fs.ErrExist):
		case !errors.Is(err, syscall.EILSEQ):
			t.Fatalf("create folder for %q: %v", name, err)
		}
	}
	if len(held) == 0 {
		t.Fatal("the file system holds none of the hostile names")
	}
	return held
}

func requireProgram(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("find %s: %v", name, err)
	}
	return path
}

// requireGNU returns a GNU program. Only Linux has them by default.
func requireGNU(t *testing.T, name string, family gnuref.ReferenceFamily) string {
	t.Helper()
	path, found := gnuref.GNUReference(t.Context(), name, family, "v0")
	if !found && runtime.GOOS == "linux" {
		t.Fatalf("%s %s is not installed", family, name)
	}
	if !found {
		t.Skipf("%s %s is not installed", family, name)
	}
	return path
}

// bundledGit is the git the product runs for bisect state and filters.
func bundledGit(t *testing.T) string {
	t.Helper()
	path, err := gitengine.BinaryPath()
	if err != nil {
		t.Fatalf("find bundled git: %v", err)
	}
	return path
}
