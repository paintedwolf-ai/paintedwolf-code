//go:build darwin || linux

package adapter

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestMaterializedContentRefusesSwappedEntries(t *testing.T) {
	for _, stage := range []string{"copy", "save", "pristine"} {
		for _, kind := range []string{"link", "pipe"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				source := agedTree(t, 1)
				outside := filepath.Join(t.TempDir(), "outside")
				testutil.FailErr(t, "write unrelated file", os.WriteFile(outside, []byte("outside"), 0600))
				const rel = "dir/f00.txt"
				path := filepath.Join(source, rel)
				var adp *EagerCopyAdapter
				if stage == "save" {
					var view *PreparedView
					adp, view = prepareClonedView(t, "save", source)
					path = filepath.Join(view.PrimaryWorkPath, rel)
					testutil.FailErr(t, "edit working file", os.WriteFile(path, []byte("a shorter edit"), 0600))
				}
				original := contentOpen
				changed := false
				contentOpen = func(name string) (*os.File, error) {
					if name == path && !changed {
						changed = true
						if err := os.Remove(path); err != nil {
							return nil, err
						}
						if kind == "link" {
							if err := os.Symlink(outside, path); err != nil {
								return nil, err
							}
						} else if err := unix.Mkfifo(path, 0600); err != nil {
							return nil, err
						}
					}
					return original(name)
				}
				t.Cleanup(func() { contentOpen = original })
				var err error
				switch stage {
				case "save":
					_, release, barrierErr := adp.CheckpointBarrier(t.Context(), "save")
					if release != nil {
						testutil.FailErr(t, "release barrier", release())
					}
					err = barrierErr
				case "copy":
					adp = NewEagerCopyAdapter()
					_, err = adp.Prepare(t.Context(), PrepareRequest{ViewID: "copy", RuntimeDir: t.TempDir(), CloneFile: func(string, string) (bool, error) { return false, nil }, Grants: []RootGrant{{RootID: "repo", SourcePath: source, IsPrimary: true}}})
					if err == nil {
						_, _ = adp.Release(t.Context(), "copy")
					}
				case "pristine":
					lower := newPristineLowerProvider("repo", source, []statRecord{{Root: "repo", Rel: rel, Kind: layeredfs.EntryRegular}})
					file, _, readErr := lower.OpenRead(rel)
					if file != nil {
						_ = file.Close()
					}
					err = readErr
				}
				if !changed || !errors.Is(err, layeredfs.ErrSourceChangedDuringCapture) {
					t.Fatalf("changed %v, result %v", changed, err)
				}
			})
		}
	}
}
