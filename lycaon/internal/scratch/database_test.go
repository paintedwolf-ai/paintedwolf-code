package scratch_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDatabaseStateIsPrivateAndReclaimedWithSession(t *testing.T) {
	f := scratch.New(t.TempDir())
	dirs, err := f.Ensure("investigation")
	testutil.FailErr(t, "ensure", err)
	for _, visible := range []string{dirs.Output, dirs.Scratch} {
		rel, err := filepath.Rel(visible, dirs.Database)
		testutil.FailErr(t, "relative", err)
		if filepath.IsLocal(rel) {
			t.Fatalf("database nested under %v", visible)
		}
	}
	if _, err := os.Stat(dirs.Database); !os.IsNotExist(err) {
		t.Fatal("discovery created durable database directory")
	}
	testutil.FailErr(t, "create", f.CreateDatabase("investigation"))
	file, err := os.CreateTemp(dirs.Database, "checkpoint-")
	testutil.FailErr(t, "private file", err)
	n, err := file.WriteString("private")
	testutil.FailErr(t, "data", err)
	testutil.FailErr(t, "close", file.Close())
	present, size, err := f.Inventory(t.Context(), scratch.Investigations)
	testutil.FailErr(t, "inventory", err)
	if !present || size != int64(n) {
		t.Fatal(present, size)
	}
	kept, err := f.Reclaim(t.Context(), scratch.WorkFiles, func(string) (func(), bool) { return func() {}, true })
	testutil.FailErr(t, "clear work files", err)
	if _, err := os.Stat(file.Name()); err != nil || len(kept) != 0 {
		t.Fatalf("clearing work files reached saved investigations: kept=%v err=%v", kept, err)
	}
	kept, err = f.Reclaim(t.Context(), scratch.Investigations, func(string) (func(), bool) { return nil, false })
	testutil.FailErr(t, "preserve active", err)
	if len(kept) != 1 || kept[0] != "investigation" {
		t.Fatal(kept)
	}
	testutil.FailErr(t, "clear", f.Remove("investigation"))
	if _, err := os.Stat(file.Name()); !os.IsNotExist(err) {
		t.Fatalf("clearing the investigation left its storage accessible: %v", err)
	}
}
