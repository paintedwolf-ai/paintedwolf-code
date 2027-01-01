package projectremoval

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A folder that an earlier attempt moved aside is proven again before it is deleted,
// whatever stands at its place by then.
func TestFolderMovedAsideIsDeletedOnlyWhenProvenAgain(t *testing.T) {
	type place string
	const free, occupied, empty place = "free", "occupied", "empty folder"
	for _, draft := range []bool{false, true} {
		for _, ours := range []bool{false, true} {
			for _, used := range []bool{false, true} {
				for _, at := range []place{free, occupied, empty} {
					t.Run(fmt.Sprintf("draft=%v ours=%v used=%v place=%s", draft, ours, used, at), func(t *testing.T) {
						o, reg, id := fixture(t)
						managed := ManagedFiles{DataDir: t.TempDir(), Projects: reg}
						o.Managed = managed
						original, suffix := project.HostDataDir(managed.DataDir, id), ""
						if draft {
							original, suffix = project.DraftFolders(managed.DataDir, id)[0], "-draft-0"
						}
						writeWork(t, original)
						operation := interruptRemoval(t, o, managed, reg.rows[id])
						delete(reg.rows, id)
						_, staged, err := managed.paths(id, operation)
						testutil.FailErr(t, "paths", err)
						staged += suffix
						if ours {
							testutil.FailErr(t, "move aside", os.Rename(original, staged))
						} else {
							testutil.FailErr(t, "move the recorded folder", os.Rename(original, filepath.Join(t.TempDir(), "elsewhere")))
							writeWork(t, staged)
						}
						switch at {
						case occupied:
							testutil.FailErr(t, "create occupant", os.MkdirAll(original, 0o700))
							testutil.FailErr(t, "write occupant", os.WriteFile(filepath.Join(original, "later"), nil, 0o600))
						case empty:
							testutil.FailErr(t, "create occupant", os.MkdirAll(original, 0o700))
						case free:
						}
						if used {
							attachProject(reg, original)
						}
						testutil.FailErr(t, "recover", o.Recover(t.Context()))

						deleted := ours && !used
						want := wire.ManagedFilesStateRetained
						if deleted && at == free {
							want = wire.ManagedFilesStateRemoved
						}
						receipt, err := o.Result(t.Context(), id, operation)
						testutil.FailErr(t, "read receipt", err)
						if receipt.ManagedFilesState != want {
							t.Errorf("receipt = %s, want %s", receipt.ManagedFilesState, want)
						}
						switch {
						case deleted:
							requireGone(t, staged)
						case at == free:
							requireWork(t, original)
							requireGone(t, staged)
						default:
							requireWork(t, staged)
						}
						if at == occupied {
							_, err := os.Stat(filepath.Join(original, "later"))
							testutil.FailErr(t, "find the occupant", err)
						}
						if at == empty {
							entries, err := os.ReadDir(original)
							testutil.FailErr(t, "read the occupant", err)
							if len(entries) != 0 {
								t.Errorf("the empty occupant was replaced: %v", entries)
							}
						}
					})
				}
			}
		}
	}
}

// A deletion that stops halfway leaves the folder provable.
func TestInterruptedDeletionOfAFolderIsFinished(t *testing.T) {
	o, reg, id := fixture(t)
	managed := ManagedFiles{DataDir: t.TempDir(), Projects: reg}
	o.Managed = managed
	original := project.HostDataDir(managed.DataDir, id)
	writeWork(t, filepath.Join(original, "locked"))
	operation := interruptRemoval(t, o, managed, reg.rows[id])
	delete(reg.rows, id)
	testutil.FailErr(t, "lock", os.Chmod(filepath.Join(original, "locked"), 0o500))
	testutil.FailErr(t, "recover", o.Recover(t.Context()))
	_, staged, err := managed.paths(id, operation)
	testutil.FailErr(t, "paths", err)
	receipt, err := o.Result(t.Context(), id, operation)
	testutil.FailErr(t, "read receipt", err)
	if receipt.ManagedFilesState != wire.ManagedFilesStatePending {
		t.Fatalf("receipt of a deletion that failed = %s", receipt.ManagedFilesState)
	}
	testutil.FailErr(t, "unlock", os.Chmod(filepath.Join(staged, "locked"), 0o700))
	testutil.FailErr(t, "recover again", o.Recover(t.Context()))
	requireGone(t, staged)
	requireGone(t, original)
}

// openAttachment stops an attachment after it found its folder and before it commits.
type openAttachment struct{ found, commit chan struct{} }

func (o openAttachment) EnqueueProjectTx(context.Context, *sql.Tx, string, any) error {
	close(o.found)
	<-o.commit
	return nil
}
func (openAttachment) Notify() {}

// writes reports that a transaction is about to wait for the one before it.
type writes struct {
	db.Handle
	waiting chan struct{}
}

func (w *writes) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if w.waiting != nil {
		close(w.waiting)
		w.waiting = nil
	}
	return w.Handle.BeginTx(ctx, opts)
}

// attachDuringRemoval starts an attachment after the removal first looked for roots,
// and lets it commit once the removal looks again with the folder moved aside.
type attachDuringRemoval struct {
	*project.SQLRegistry
	writes *writes
	attach func()
	open   openAttachment
	asked  int
}

func (r *attachDuringRemoval) HoldRoots(ctx context.Context, fn func([]string) error) error {
	r.asked++
	switch r.asked {
	case 1:
		err := r.SQLRegistry.HoldRoots(ctx, fn)
		go r.attach()
		<-r.open.found
		return err
	case 2:
		waiting, done := make(chan struct{}), make(chan error, 1)
		r.writes.waiting = waiting
		go func() { done <- r.SQLRegistry.HoldRoots(ctx, fn) }()
		select {
		case <-waiting:
			close(r.open.commit)
			return <-done
		case err := <-done:
			defer close(r.open.commit)
			return err
		}
	}
	return r.SQLRegistry.HoldRoots(ctx, fn)
}

// An attachment that found the folder before the removal moved it aside keeps it.
func TestAttachmentOpenDuringRemovalKeepsItsFolder(t *testing.T) {
	for name, sub := range map[string]string{"the folder": ".", "a folder in it": "sub"} {
		t.Run(name, func(t *testing.T) {
			o, reg, id := fixture(t)
			database := testdbfixture.Open(t, "projects.db")
			other := project.NewSQLRegistry(database)
			saved, err := other.Create(t.Context(), project.CreateParams{Name: "other", Roots: []project.AttachRootParams{{Path: t.TempDir()}}})
			testutil.FailErr(t, "create the other project", err)
			open := openAttachment{found: make(chan struct{}), commit: make(chan struct{})}
			other.SetEventOutbox(open)

			dataDir := t.TempDir()
			folder := filepath.Join(project.DraftFolders(dataDir, id)[0], sub)
			writeWork(t, folder)
			attached := make(chan error, 1)
			handle := &writes{Handle: database}
			managed := ManagedFiles{DataDir: dataDir, Projects: &attachDuringRemoval{
				SQLRegistry: project.NewSQLRegistry(handle), writes: handle, open: open, attach: func() {
					_, err := other.AttachRoot(t.Context(), saved.ID, project.AttachRootParams{Path: folder})
					attached <- err
				},
			}}
			o.Managed = managed
			operation := interruptRemoval(t, o, managed, reg.rows[id])
			delete(reg.rows, id)
			testutil.FailErr(t, "recover", o.Recover(t.Context()))
			testutil.FailErr(t, "attach", <-attached)
			requireWork(t, folder)
			receipt, err := o.Result(t.Context(), id, operation)
			testutil.FailErr(t, "read receipt", err)
			if receipt.ManagedFilesState != wire.ManagedFilesStateRetained {
				t.Errorf("receipt = %s, want retained", receipt.ManagedFilesState)
			}
		})
	}
}

func requireGone(t *testing.T, folder string) {
	t.Helper()
	if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s remains: %v", folder, err)
	}
}

// A deletion can stop after the marker and before the folder itself.
func TestEmptyFolderLeftByADeletionIsFinished(t *testing.T) {
	for _, used := range []bool{false, true} {
		t.Run(fmt.Sprintf("used=%v", used), func(t *testing.T) {
			o, reg, id := fixture(t)
			managed := ManagedFiles{DataDir: t.TempDir(), Projects: reg}
			o.Managed = managed
			original := project.HostDataDir(managed.DataDir, id)
			writeWork(t, original)
			operation := interruptRemoval(t, o, managed, reg.rows[id])
			delete(reg.rows, id)
			_, staged, err := managed.paths(id, operation)
			testutil.FailErr(t, "paths", err)
			testutil.FailErr(t, "delete the folder", os.RemoveAll(original))
			testutil.FailErr(t, "leave it empty", os.MkdirAll(staged, 0o700))
			if used {
				attachProject(reg, original)
			}
			testutil.FailErr(t, "recover", o.Recover(t.Context()))
			requireGone(t, staged)
			want := wire.ManagedFilesStateRemoved
			if used {
				want = wire.ManagedFilesStateRetained
				_, err := os.Stat(original)
				testutil.FailErr(t, "find the folder of the other project", err)
			} else {
				requireGone(t, original)
			}
			receipt, err := o.Result(t.Context(), id, operation)
			testutil.FailErr(t, "read receipt", err)
			if receipt.ManagedFilesState != want {
				t.Errorf("receipt = %s, want %s", receipt.ManagedFilesState, want)
			}
		})
	}
}

// Chats publish what they save under the same device while a project's files wait to be
// deleted, for a backup that may take long, and while they are deleted.
func TestProjectRemovalKeepsNoPublicationWaiting(t *testing.T) {
	o, reg, id := fixture(t)
	managed := ManagedFiles{DataDir: t.TempDir(), Projects: reg}
	original := project.HostDataDir(managed.DataDir, id)
	writeWork(t, original)
	operation := interruptRemoval(t, o, managed, reg.rows[id])
	delete(reg.rows, id)
	device := bloblifecycle.ForDevice(managed.DataDir)
	requireFree := func(when string) {
		t.Helper()
		if !device.TryRLock() {
			t.Fatalf("a publication waits %s", when)
		}
		device.RUnlock()
	}
	managed.Projects = heldRegistry{registry: reg, during: func() { requireFree("while the files are removed") }}

	device.Folders.RLock()
	done := make(chan error, 1)
	go func() {
		state, err := managed.Remove(t.Context(), id, operation, true)
		if err == nil && state != wire.ManagedFilesStateRemoved {
			err = fmt.Errorf("files are %s", state)
		}
		done <- err
	}()
	testutil.WaitFor(t, "the removal to wait for the backup", func() bool {
		if !device.Folders.TryRLock() {
			return true
		}
		device.Folders.RUnlock()
		return false
	})
	requireFree("while the removal waits for a backup")
	requireWork(t, original)
	device.Folders.RUnlock()
	testutil.FailErr(t, "remove", testutil.Receive(t, "the removal", done))
	requireGone(t, original)
}

// heldRegistry observes the moment at which a removal asks who uses a folder.
type heldRegistry struct {
	*registry
	during func()
}

func (r heldRegistry) HoldRoots(ctx context.Context, fn func([]string) error) error {
	r.during()
	return r.registry.HoldRoots(ctx, fn)
}
