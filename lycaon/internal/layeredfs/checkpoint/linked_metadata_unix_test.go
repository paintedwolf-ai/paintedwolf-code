//go:build darwin || linux

package checkpoint

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestHardLinkChoiceKeepsIndependentFields(t *testing.T) {
	for _, other := range []string{"a", "z"} {
		t.Run(other, func(t *testing.T) {
			root := seedProject(t, map[string]string{"item": "body"})
			first, second := filepath.Join(root, "item"), filepath.Join(root, other)
			testutil.FailErr(t, "seed group", os.Link(first, second))
			core, err := layeredfs.New(layeredfs.Config{ViewID: "edits", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: root, IsPrimary: true}}})
			testutil.FailErr(t, "worker", err)
			defer func() { _ = core.ReleaseView() }()
			for _, name := range []string{"item", other} {
				_, err := core.Lstat(inPrimary(name))
				testutil.FailErr(t, "read original name", err)
			}
			testutil.FailErr(t, "worker attribute", core.SetXattr(inPrimary("item"), "user.worker", []byte("new"), false))
			promoter, initial := previewView(t, core, root, func() {
				testutil.FailErr(t, "split names", os.Remove(second))
				testutil.FailErr(t, "different project mode", os.WriteFile(second, []byte("body"), 0600))
				for _, name := range []string{first, second} {
					testutil.FailErr(t, "project attribute", unix.Lsetxattr(name, "user.project", []byte("keep"), 0))
				}
			})
			if len(initial.Conflicts) == 0 {
				t.Fatal("different modes need a choice")
			}
			apply := ConflictResolution{Choice: ResolutionApplyWorker}
			preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked", Resolutions: map[layeredfs.QualifiedPath]ConflictResolution{inPrimary("item"): apply, inPrimary(other): apply}})
			testutil.FailErr(t, "choose worker", err)
			if len(preview.Conflicts) != 0 {
				t.Fatalf("unresolved: %+v", preview.Conflicts)
			}
			_, err = promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
			testutil.FailErr(t, "land", err)
			a, err := os.Stat(first)
			testutil.FailErr(t, "item", err)
			b, err := os.Stat(second)
			testutil.FailErr(t, "sibling", err)
			if !os.SameFile(a, b) || a.Mode().Perm() != 0640 {
				t.Fatalf("group: %v %v", a, b)
			}
			for key, want := range map[string]string{"user.project": "keep", "user.worker": "new"} {
				buf := make([]byte, 64)
				n, err := unix.Lgetxattr(first, key, buf)
				if err != nil || string(buf[:n]) != want {
					t.Errorf("attribute %s: %v %q, want %q", key, err, buf, want)
				}
			}
		})
	}
}
