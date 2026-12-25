//go:build linux || darwin

package declindex

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/mappedfile"
	"github.com/lycaon/lycaon/internal/workcount"
)

func TestMain(m *testing.M) {
	mappedfile.ServeIfChild()
	os.Exit(m.Run())
}

// A stored row must never outlive the bytes it describes: once it settles,
// every way of changing the file changes its key, and a program that could
// change it unseen keeps it from settling.
func TestStoredRowsFollowEveryWayOfChangingAFile(t *testing.T) {
	settled := false
	for _, parent := range changeFloorTestDirs {
		t.Run(filepath.Base(parent), func(t *testing.T) {
			dir := t.TempDir()
			if parent != "" {
				var err error
				dir, err = os.MkdirTemp(parent, "change-floor") //nolint:usetesting // must sit on the target filesystem under test
				testutil.FailErr(t, "create directory", err)
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
			}
			mgr := newTestManager(t)
			ext := &testVersionedExtractor{version: "v1"}
			dir = filepath.Join(dir, "tree")
			testutil.FailErr(t, "create tree", os.Mkdir(dir, 0o700))
			path := filepath.Join(dir, "a.go")
			expect := func(want string) {
				t.Helper()
				waitForLaterTick(t, path)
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
			opens := workcount.For("catalog_declaration_file_opens")
			before := opens.Count("r")
			expect("Bravo")
			settled = settled || opens.Count("r") == before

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
	if !settled {
		t.Error("an unchanged file was opened again on every measured file system")
	}
}

// waitForLaterTick returns once a new write would get a later ctime than path
// has, so that a shared clock tick is not what keeps its row from settling.
func waitForLaterTick(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	testutil.FailErr(t, "stat", err)
	for changed := FileStampOf(info).Changed; changeClock(t) <= changed && t.Context().Err() == nil; {
		runtime.Gosched()
	}
}
