package hostsyntax_test

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/hostsyntax/hostsyntaxtest"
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

// missingConsumer skips an invariant whose real consumer is absent, except in
// native qualification, where a missing consumer fails the lane.
func missingConsumer(t *testing.T, name string, err error) {
	t.Helper()
	if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
		t.Fatalf("native qualification requires %s: %v", name, err)
	}
	t.Skipf("%s is unavailable on this host: %v", name, err)
}

func requireProgram(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		missingConsumer(t, name, err)
	}
	return path
}

// bundledGit is the git the product runs for bisect state and filters.
func bundledGit(t *testing.T) string {
	t.Helper()
	path, err := gitengine.BinaryPath()
	if err != nil {
		missingConsumer(t, "bundled git", err)
	}
	return path
}
