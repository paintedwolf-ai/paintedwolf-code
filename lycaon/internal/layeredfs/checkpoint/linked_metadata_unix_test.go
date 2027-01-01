//go:build darwin || linux

package checkpoint

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestHardLinkChoiceKeepsIndependentFields(t *testing.T) {
	const original = "before\n2\n3\n4\nbefore\n"
	const written = "worker\n2\n3\n4\nbefore\n"
	for _, field := range []string{"permissions", "attribute", "absent", "content", "common"} {
		for _, other := range []string{"a", "z"} {
			t.Run(field+"/"+other, func(t *testing.T) {
				root := seedProject(t, map[string]string{"item": original, other: original})
				first, second := filepath.Join(root, "item"), filepath.Join(root, other)
				started, err := os.Stat(first)
				testutil.FailErr(t, "started from", err)
				mode := started.Mode().Perm()

				core, err := layeredfs.New(layeredfs.Config{ViewID: "edits", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: root, IsPrimary: true}}})
				testutil.FailErr(t, "worker", err)
				defer func() { _ = core.ReleaseView() }()
				testutil.FailErr(t, "replace other", core.Unlink(inPrimary(other), false))
				_, err = core.Link(inPrimary("item"), inPrimary(other))
				testutil.FailErr(t, "join names", err)
				testutil.FailErr(t, "worker attribute", core.SetXattr(inPrimary("item"), "user.worker", []byte("new"), false))
				wantBody := original
				if field == "content" || field == "common" {
					wantBody = written
					_, err = core.WriteFile(inPrimary("item"), []byte(written), 0640)
					testutil.FailErr(t, "worker edit", err)
				}
				var before []string
				promoter, initial := previewView(t, core, root, func() {
					for _, name := range []string{first, second} {
						testutil.FailErr(t, "mode", os.Chmod(name, 0600))
						testutil.FailErr(t, "project attribute", unix.Lsetxattr(name, "user.project", []byte("keep"), 0))
					}
					switch field {
					case "permissions", "common":
						if field == "common" {
							for _, name := range []string{first, second} {
								testutil.FailErr(t, "same project edit", os.WriteFile(name, []byte("before\n2\n3\n4\nproject\n"), 0600))
							}
						}
						testutil.FailErr(t, "original mode", os.Chmod(first, 0640))
					case "attribute", "absent":
						testutil.FailErr(t, "first only", unix.Lsetxattr(first, "user.disputed", []byte("one"), 0))
						if field == "attribute" {
							testutil.FailErr(t, "other value", unix.Lsetxattr(second, "user.disputed", []byte("two"), 0))
						}
					case "content":
						testutil.FailErr(t, "project edit", os.WriteFile(second, []byte("before\n2\n3\n4\nproject\n"), 0600))
					}
					before = projectState(t, root, true)
				})
				if len(initial.Conflicts) == 0 {
					t.Fatalf("different fields need a choice: %+v", initial.PlannedChanges)
				}
				apply := ConflictResolution{Choice: ResolutionApplyWorker}
				preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked", Resolutions: map[layeredfs.QualifiedPath]ConflictResolution{inPrimary("item"): apply, inPrimary(other): apply}})
				testutil.FailErr(t, "choose worker", err)
				if len(preview.Conflicts) != 0 {
					t.Fatalf("unresolved: %+v", preview.Conflicts)
				}
				dir := filepath.Join(t.TempDir(), "tx")
				txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "link"})
				testutil.FailErr(t, "begin", err)
				_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
				testutil.FailErr(t, "land", err)
				a, err := os.Stat(first)
				testutil.FailErr(t, "item", err)
				b, err := os.Stat(second)
				testutil.FailErr(t, "sibling", err)
				if !os.SameFile(a, b) || a.Mode().Perm() != mode {
					t.Fatalf("group: %v %v", a, b)
				}
				if data, err := os.ReadFile(first); err != nil || string(data) != wantBody {
					t.Errorf("body: %q %v", data, err)
				}
				check := func(name, key, want string) {
					t.Helper()
					buf := make([]byte, 64)
					n, err := unix.Lgetxattr(name, key, buf)
					if err != nil || string(buf[:n]) != want {
						t.Errorf("attribute %s: %v, want %q", key, err, want)
					}
				}
				check(first, "user.project", "keep")
				check(first, "user.worker", "new")
				size, err := unix.Llistxattr(first, nil)
				testutil.FailErr(t, "attribute list size", err)
				names := make([]byte, size)
				n, err := unix.Llistxattr(first, names)
				testutil.FailErr(t, "attribute list", err)
				if bytes.Contains(append([]byte{0}, names[:n]...), []byte("\x00user.disputed\x00")) {
					t.Error("kept a disputed attribute")
				}
				testutil.FailErr(t, "restore", recoverDir(t, dir))
				if after := projectState(t, root, true); !slices.Equal(before, after) {
					t.Errorf("restored: %v, want %v", after, before)
				}
				checkAbsent := func(name, key string) {
					t.Helper()
					sz, err := unix.Llistxattr(name, nil)
					testutil.FailErr(t, "attribute list size", err)
					raw := make([]byte, sz)
					n, err := unix.Llistxattr(name, raw)
					testutil.FailErr(t, "attribute list", err)
					if bytes.Contains(append([]byte{0}, raw[:n]...), []byte("\x00"+key+"\x00")) {
						t.Errorf("attribute %s still present on %s after restore", key, name)
					}
				}
				check(first, "user.project", "keep")
				check(second, "user.project", "keep")
				checkAbsent(first, "user.worker")
				checkAbsent(second, "user.worker")
				if field == "attribute" || field == "absent" {
					check(first, "user.disputed", "one")
				} else {
					checkAbsent(first, "user.disputed")
				}
				if field == "attribute" {
					check(second, "user.disputed", "two")
				} else {
					checkAbsent(second, "user.disputed")
				}
			})
		}
	}
}
