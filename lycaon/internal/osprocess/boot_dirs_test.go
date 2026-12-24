package osprocess

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEndedBootDirsNamesOnlyTaggedDirectoriesOfAnotherBoot(t *testing.T) {
	parent := t.TempDir()
	current := bootTag("5D2A77C0-0000-4000-8000-000000000000")
	for name, dir := range map[string]bool{
		"work-0a1b2c3d-1": true, "work-" + current + "-1": true, "work-unknown-1": true, "work-1234": true,
		"work-0a1b2c3d": true, "other-0a1b2c3d-1": true, "work-0a1b2c3d-file": false,
	} {
		path := filepath.Join(parent, name)
		if dir {
			testutil.FailErr(t, "create directory", os.Mkdir(path, 0o700))
		} else {
			testutil.FailErr(t, "create file", os.WriteFile(path, nil, 0o600))
		}
	}
	got, err := endedBootDirs(parent, "work-", current)
	testutil.FailErr(t, "list ended directories", err)
	if want := []string{filepath.Join(parent, "work-0a1b2c3d-1")}; !slices.Equal(got, want) {
		t.Fatalf("ended directories = %q want %q", got, want)
	}
	missing, err := endedBootDirs(filepath.Join(parent, "missing"), "work-", current)
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing parent = %q, %v", missing, err)
	}
}
