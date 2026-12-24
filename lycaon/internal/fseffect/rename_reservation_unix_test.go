//go:build darwin || linux

package fseffect

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Where a filesystem renames only by replacing, the reserved name decides.
func TestReservedNameTakesTheFileOrKeepsItsOccupant(t *testing.T) {
	root := t.TempDir()
	dir, err := os.Open(root)
	testutil.FailErr(t, "open folder", err)
	defer func() { _ = dir.Close() }()
	fd := int(dir.Fd())
	for _, name := range []string{"first", "second"} {
		testutil.FailErr(t, "stage "+name, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	testutil.FailErr(t, "take a free name", renameOverReservation(fd, "first", fd, "saved"))
	if err := renameOverReservation(fd, "second", fd, "saved"); !os.IsExist(err) {
		t.Fatalf("take an occupied name: %v", err)
	}
	if err := renameOverReservation(fd, "missing", fd, "other"); err == nil {
		t.Fatal("published a missing file")
	}
	entries, err := os.ReadDir(root)
	testutil.FailErr(t, "list folder", err)
	saved, err := os.ReadFile(filepath.Join(root, "saved"))
	if err != nil || string(saved) != "first" || len(entries) != 2 {
		t.Fatalf("saved = %q, %v; folder holds %v", saved, err, entries)
	}
}
