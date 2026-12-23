//go:build linux || darwin

package declindex

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/mappedfile"
)

func TestMain(m *testing.M) {
	mappedfile.ServeIfChild()
	os.Exit(m.Run())
}

// A stored row must never outlive the bytes it describes: once it settles,
// every way of changing the file changes its key, and a program that could
// change it unseen keeps it from settling.
func TestStoredRowsFollowEveryWayOfChangingAFile(t *testing.T) {
	for _, parent := range changeFloorTestDirs {
		t.Run(filepath.Base(parent), func(t *testing.T) {
			dir := t.TempDir()
			if parent != "" {
				var err error
				dir, err = os.MkdirTemp(parent, "change-floor")
				testutil.FailErr(t, "create directory", err)
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
			}
			mgr := newTestManager(t)
			ext := &testVersionedExtractor{version: "v1"}
			clock := filepath.Join(dir, "clock")
			dir = filepath.Join(dir, "tree")
			testutil.FailErr(t, "create tree", os.Mkdir(dir, 0o700))
			path := filepath.Join(dir, "a.go")
			expect := func(want string) {
				t.Helper()
				waitForLaterTick(t, path, clock)
				res, err := mgr.Enumerate(t.Context(), "p|r", Query{ProjectID: "p", RootID: "r", RootPath: dir, Extractor: ext})
				testutil.FailErr(t, "enumerate", err)
				names := make([]string, len(res.Rows))
				for i, row := range res.Rows {
					names[i] = row.Name
				}
				if !slices.Equal(names, []string{want}) {
					t.Fatalf("declarations = %v, want %s", names, want)
				}
			}

			testutil.FailErr(t, "write", os.WriteFile(path, []byte("DECL function Alpha\n"), 0o600))
			expect("Alpha")
			testutil.FailErr(t, "overwrite in place", os.WriteFile(path, []byte("DECL function Bravo\n"), 0o600))
			expect("Bravo")

			mapped := mappedfile.Map(t, path, len("DECL function Bravo\n"))
			testutil.FailErr(t, "first mapped store", mapped.Write([]byte("DECL function Candy\n")))
			if mappedWritersVisible {
				expect("Candy")
			}
			// This store leaves every field of the revision key unchanged.
			testutil.FailErr(t, "second mapped store", mapped.Write([]byte("DECL function Delta\n")))
			live, err := os.ReadFile(path)
			testutil.FailErr(t, "direct read", err)
			if string(live) != "DECL function Delta\n" {
				t.Fatalf("direct read = %q, want the mapped bytes", live)
			}
			if !mappedWritersVisible {
				testutil.FailErr(t, "flush", mapped.Sync())
			}
			expect("Delta")
		})
	}
}

// waitForLaterTick returns once a new write would get a later ctime than path
// has, so that a shared clock tick is not what keeps its row from settling.
func waitForLaterTick(t *testing.T, path, clock string) {
	t.Helper()
	changed := func(name string) int64 {
		info, err := os.Stat(name)
		testutil.FailErr(t, "stat", err)
		return defaultFileStamp(info).Changed
	}
	for last := changed(path); t.Context().Err() == nil; {
		testutil.FailErr(t, "write clock file", os.WriteFile(clock, []byte("x"), 0o600))
		if changed(clock) > last {
			return
		}
	}
}

// Only the table of measured file systems may allow a floor: files that have one
// lose it when the table is empty.
func TestChangeFloorNeedsAMeasuredFileSystem(t *testing.T) {
	floors := func() []bool {
		known := make([]bool, len(changeFloorTestDirs))
		for i, parent := range changeFloorTestDirs {
			file, err := os.CreateTemp(parent, "change-floor")
			testutil.FailErr(t, "create file", err)
			path := file.Name()
			t.Cleanup(func() { _ = os.Remove(path) })
			testutil.FailErr(t, "close writer", file.Close())
			reader, err := os.Open(path)
			testutil.FailErr(t, "open", err)
			_, known[i] = defaultChangeFloor(reader)
			testutil.FailErr(t, "close reader", reader.Close())
		}
		return known
	}
	if !slices.Contains(floors(), true) {
		t.Fatal("no change floor on any measured file system")
	}
	measured := measuredFileSystems
	t.Cleanup(func() { measuredFileSystems = measured })
	measuredFileSystems = nil
	if slices.Contains(floors(), true) {
		t.Fatal("change floor on a file system that was not measured")
	}
}
