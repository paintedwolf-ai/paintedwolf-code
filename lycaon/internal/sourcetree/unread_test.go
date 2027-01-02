//go:build darwin || linux

package sourcetree

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whatever keeps an open folder from being read, its known rows stay, a folder
// without known rows says only that it is unavailable, and the rows return once
// it can be read.
func TestUnreadableFolderKeepsItsRowsAndReturns(t *testing.T) {
	failures := map[string]struct{ fail, mend func(dir string) error }{
		"no permission": {
			func(dir string) error { return os.Chmod(dir, 0) },
			func(dir string) error { return os.Chmod(dir, 0o700) },
		},
		"gone": {
			func(dir string) error { return os.Rename(dir, dir+"-away") },
			func(dir string) error { return os.Rename(dir+"-away", dir) },
		},
		"not a folder": {
			func(dir string) error {
				return errors.Join(os.Rename(dir, dir+"-away"), os.WriteFile(dir, nil, 0o600))
			},
			func(dir string) error { return errors.Join(os.Remove(dir), os.Rename(dir+"-away", dir)) },
		},
	}
	for name, failure := range failures {
		for _, known := range []bool{true, false} {
			state := " before its first listing"
			if known {
				state = " after a listing"
			}
			t.Run(name+state, func(t *testing.T) {
				view, _ := viewFixture(t)
				place := filepath.Join(fspath.CanonicalPath(t.TempDir()), "place")
				testutil.FailErr(t, "create folder", os.Mkdir(place, 0o700))
				testutil.FailErr(t, "create file", os.WriteFile(filepath.Join(place, "a.txt"), nil, 0o600))
				identity := directoryIdentity(t, place)
				root := Root{Root: sourcecatalog.Root{ID: "place", Path: place, OnDemand: true, DirectoryIdentity: identity}, Label: "place"}
				_, err := view.ReplaceOnDemandRoots(t.Context(), []Root{root})
				testutil.FailErr(t, "add folder", err)
				open := IntentEntry{Address: Address{Root: root.ID, Path: "."}, Disclosure: Disclosure{Open: true}}
				want := []string{"directory ."}
				if known {
					testutil.FailErr(t, "open folder", view.Disclose(t.Context(), nil, open))
					waitForPlaceRows(t, view, root.ID, []string{"directory .", "file a.txt"})
					want = append(want, "file a.txt")
				} else {
					want = append(want, sourcecatalog.DirectoryUnavailable+" .")
				}
				testutil.FailErr(t, "make folder unreadable", failure.fail(place))
				t.Cleanup(func() { _ = failure.mend(place) })
				testutil.FailErr(t, "open folder", view.Disclose(t.Context(), nil, open))
				testutil.WaitFor(t, "the failed read is noted", func() bool {
					view.mu.Lock()
					defer view.mu.Unlock()
					return view.unread[open.Address]
				})
				waitForPlaceRows(t, view, root.ID, want)

				testutil.FailErr(t, "mend folder", failure.mend(place))
				testutil.FailErr(t, "add a file", os.WriteFile(filepath.Join(place, "b.txt"), nil, 0o600))
				view.RereadUnread()
				waitForPlaceRows(t, view, root.ID, []string{"directory .", "file a.txt", "file b.txt"})
			})
		}
	}
}

func directoryIdentity(t *testing.T, dir string) string {
	t.Helper()
	file, err := os.Open(dir)
	testutil.FailErr(t, "open folder for its identity", err)
	defer func() { _ = file.Close() }()
	identity, err := fspath.FileIdentity(file)
	testutil.FailErr(t, "read folder identity", err)
	return identity
}

func waitForPlaceRows(t *testing.T, view *View, root string, want []string) {
	t.Helper()
	var got []string
	t.Cleanup(func() { t.Logf("rows = %q, want %q", got, want) })
	testutil.WaitFor(t, "the folder's rows", func() bool {
		frame, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 100})
		testutil.FailErr(t, "read rows", err)
		got = nil
		for _, row := range frame.Rows {
			if row.Address.Root == root {
				got = append(got, row.Kind+" "+row.Address.Path)
			}
		}
		return slices.Equal(got, want)
	})
}
