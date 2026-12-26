package workerplacement

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestIdlePlacementCannotLendItsIdentity(t *testing.T) {
	for _, stop := range []bool{true, false} {
		t.Run(fmt.Sprintf("stopAfterMarker=%t", stop), func(t *testing.T) {
			state := t.TempDir()
			path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
			var first Folder
			if stop {
				first = Folder{ID: "interrupted", Path: path, VolumeRoot: filepath.Dir(path), Kind: KindVolumeRoot}
				testutil.FailErr(t, "record first volume", save(state, Registry{FormatVersion: registryFormat, Folders: []Folder{first}}))
				testutil.FailErr(t, "first folder", os.Mkdir(path, 0o700))
				testutil.FailErr(t, "mark first volume", writeMarker(openTestFolder(t, path), first.ID, state))
			} else {
				d, err := reserve(t.Context(), testRequest(state, "first"), path, KindVolumeRoot)
				testutil.FailErr(t, "first worker", err)
				first = *d.Folder
			}
			testutil.FailErr(t, "disconnect first", os.Rename(path, path+".a"))
			if !stop {
				if err := ForgetBranch(t.Context(), state, "k", "first"); err == nil {
					t.Fatal("removed an absent folder")
				}
			}
			second, err := reserve(t.Context(), testRequest(state, "second"), path, KindVolumeRoot)
			testutil.FailErr(t, "second worker", err)
			savePlacementEdit(t, *second.Folder, "second")
			testutil.FailErr(t, "disconnect second", os.Rename(path, path+".b"))
			testutil.FailErr(t, "return first", os.Rename(path+".a", path))
			checkMounted := func(present bool) {
				t.Helper()
				r, err := Load(state)
				testutil.FailErr(t, "read saved identities", err)
				if _, found := r.folder(first.ID); !found || len(r.Branches) != 1 || r.Branches[BranchKey("k", "second")] != second.Folder.ID {
					t.Fatalf("wrong registration: %+v", r)
				}
				root, placed, err := PhysicalBranchRoot(state, "k", "second")
				testutil.FailErr(t, "resolve worker", err)
				available, err := BranchAvailable(state, root)
				if err != nil || !placed || available != present || Reachable(first) == present {
					t.Fatalf("first=%s second=%s available=%v want=%v err=%v", first.ID, second.Folder.ID, available, present, err)
				}
			}
			checkMounted(false)
			if _, err := Decide(t.Context(), testRequest(state, "second")); err == nil {
				t.Fatal("resumed worker on another volume")
			}
			testutil.FailErr(t, "disconnect first again", os.Rename(path, path+".a"))
			testutil.FailErr(t, "return second", os.Rename(path+".b", path))
			checkMounted(true)
			checkPlacementEdit(t, state, "second")
		})
	}
}

// On every arrival either finish normally, stop with the marker but no
// binding, or give up while detached. Revisit each disk after the other.
func TestTwoDisksNeverShareAMarker(t *testing.T) {
	var visit func(string)
	visit = func(order string) {
		if len(order) < 4 {
			for _, action := range "fsd" {
				visit(order + string(action))
			}
			return
		}
		t.Run(order, func(t *testing.T) {
			state := t.TempDir()
			path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
			var ids [2]string
			for i, action := range order {
				disk := i % 2
				away := fmt.Sprintf("%s.%d", path, disk)
				if ids[disk] != "" {
					testutil.FailErr(t, "return marked disk", os.Rename(away, path))
				}
				job := fmt.Sprintf("job-%d", i)
				d, err := reserve(t.Context(), testRequest(state, job), path, KindVolumeRoot)
				testutil.FailErr(t, "reserve", err)
				m, err := readMarker(path)
				testutil.FailErr(t, "read mounted disk", err)
				if m.ID != d.Folder.ID || m.ID == ids[1-disk] || (ids[disk] != "" && ids[disk] != m.ID) {
					t.Fatalf("arrival %d: marker=%s registered=%s prior=%v", i, m.ID, d.Folder.ID, ids)
				}
				if action == 'f' {
					testutil.FailErr(t, "release", ForgetBranch(t.Context(), state, "k", job))
					ids[disk] = ""
					continue
				}
				ids[disk] = m.ID
				if action == 's' {
					testutil.FailErr(t, "leave only the folder registration", mutate(t.Context(), state, func(r *Registry) error {
						delete(r.Branches, BranchKey("k", job))
						return save(state, *r)
					}))
				}
				testutil.FailErr(t, "swap disks", os.Rename(path, away))
				if action == 'd' {
					if err := ForgetBranch(t.Context(), state, "k", job); err == nil || !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("offline departure: %v", err)
					}
				}
			}
		})
	}
	visit("")
}
