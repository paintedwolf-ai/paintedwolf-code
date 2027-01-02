package projectremoval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestRecoverObservesProjectsAndLeavesActiveOperationsAlone(t *testing.T) {
	o, reg, retained := fixture(t)
	deleted := uuid.NewString()
	var operations []string
	for _, id := range []string{retained, deleted, retained} {
		result := wire.ProjectRemovalResult{OperationID: uuid.NewString(), ProjectID: id, ProjectState: "unknown", Extensions: []string{"keep/extension"}}
		testutil.FailErr(t, "begin interrupted receipt", o.Store.begin(t.Context(), record{ProjectID: id, Request: "{}", Result: result}))
		operations = append(operations, result.OperationID)
		if len(operations) == 3 {
			o.track(result)
		}
	}
	testutil.FailErr(t, "recover interrupted removals", o.Recover(t.Context()))
	for n, operation := range operations {
		row, found, err := o.Store.read(t.Context(), operation)
		testutil.FailErr(t, "read recovered receipt", err)
		if !found {
			t.Fatal("receipt disappeared")
		}
		if n == 2 {
			if row.Settled {
				t.Fatal("active operation was interrupted")
			}
			continue
		}
		want := "retained"
		if n == 1 {
			want = "deleted"
		}
		if !row.Settled || row.Result.ProjectState != want || row.Result.FailureCode != "removal_interrupted" {
			t.Fatalf("recovered receipt = %+v, want settled %s", row, want)
		}
	}
	if reg.rows[retained] == nil {
		t.Fatal("recovery replayed deletion")
	}
	testutil.FailErr(t, "repeat recovery", o.Recover(t.Context()))
}

func TestRecoverKeepsReceiptPendingWhenProjectReadFails(t *testing.T) {
	o, reg, id := fixture(t)
	result := wire.ProjectRemovalResult{OperationID: uuid.NewString(), ProjectID: id, ProjectState: "unknown"}
	testutil.FailErr(t, "begin receipt", o.Store.begin(t.Context(), record{ProjectID: id, Request: "{}", Result: result}))
	reg.getError = errors.New("project read unavailable")
	if err := o.Recover(t.Context()); !errors.Is(err, reg.getError) {
		t.Fatalf("recover error = %v", err)
	}
	row, _, err := o.Store.read(t.Context(), result.OperationID)
	testutil.FailErr(t, "read pending receipt", err)
	if row.Settled {
		t.Fatal("failed observation settled receipt")
	}
	reg.getError = nil
	testutil.FailErr(t, "retry recovery", o.Recover(t.Context()))
}

func TestRecoverContinuesPastUnreadableRemovalAndStopsOnCancel(t *testing.T) {
	o, reg, firstID := fixture(t)
	secondID := uuid.NewString()
	readErr := errors.New("corrupt project row")
	reg.getErrors = map[string]error{firstID: readErr}

	op1 := "0001-" + uuid.NewString()
	op2 := "0002-" + uuid.NewString()
	testutil.FailErr(t, "begin op1", o.Store.begin(t.Context(), record{
		ProjectID: firstID, Request: "{}",
		Result: wire.ProjectRemovalResult{OperationID: op1, ProjectID: firstID, ProjectState: "unknown"},
	}))
	testutil.FailErr(t, "begin op2", o.Store.begin(t.Context(), record{
		ProjectID: secondID, Request: "{}",
		Result: wire.ProjectRemovalResult{OperationID: op2, ProjectID: secondID, ProjectState: "unknown"},
	}))

	err := o.Recover(t.Context())
	if !errors.Is(err, readErr) {
		t.Fatalf("Recover error = %v, want wrapped %v", err, readErr)
	}
	row1, _, err := o.Store.read(t.Context(), op1)
	testutil.FailErr(t, "read op1", err)
	if row1.Settled {
		t.Fatal("unreadable removal op1 should remain unsettled")
	}
	row2, _, err := o.Store.read(t.Context(), op2)
	testutil.FailErr(t, "read op2", err)
	if !row2.Settled || row2.Result.ProjectState != "deleted" {
		t.Fatalf("later removal op2 should have been recovered despite op1 error: %+v", row2)
	}

	// Cancellation still stops recovery immediately without settling remaining rows.
	op3 := "0003-" + uuid.NewString()
	thirdID := uuid.NewString()
	testutil.FailErr(t, "begin op3", o.Store.begin(t.Context(), record{
		ProjectID: thirdID, Request: "{}",
		Result: wire.ProjectRemovalResult{OperationID: op3, ProjectID: thirdID, ProjectState: "unknown"},
	}))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := o.Recover(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Recover(canceled) = %v, want context.Canceled", err)
	}
	row3, _, err := o.Store.read(t.Context(), op3)
	testutil.FailErr(t, "read op3", err)
	if row3.Settled {
		t.Fatal("canceled recovery settled op3")
	}
}

type removalFolders struct {
	data, draft, aside string
	attach             func(folder string)
}

// The recorded removal is the only proof that a project's folders may go, and only
// for the folders it recorded.
func TestRecoveryRemovesOnlyTheRecordedFolders(t *testing.T) {
	for name, tc := range map[string]struct {
		// before changes the project that is deleted, after what recovery finds.
		before func(t *testing.T, f removalFolders, row *project.Project)
		after  func(t *testing.T, f removalFolders, operation string)
		// kept is the folder that holds work and stays.
		kept func(f removalFolders) string
	}{
		"stopped before the files": {},
		"stopped after the draft was moved away": {after: func(t *testing.T, f removalFolders, operation string) {
			staged := filepath.Join(filepath.Dir(filepath.Dir(f.data)), "pending-project-removals", operation+"-draft-0")
			testutil.FailErr(t, "move the draft", os.Rename(f.draft, staged))
		}},
		"another folder took the draft's place": {after: func(t *testing.T, f removalFolders, _ string) {
			testutil.FailErr(t, "move the draft", os.Rename(f.draft, filepath.Join(t.TempDir(), "elsewhere")))
			writeWork(t, f.draft)
		}, kept: func(f removalFolders) string { return f.draft }},
		"another project was saved in the draft": {after: func(t *testing.T, f removalFolders, _ string) {
			writeWork(t, filepath.Join(f.draft, "saved"))
			f.attach(filepath.Join(f.draft, "saved"))
		}, kept: func(f removalFolders) string { return filepath.Join(f.draft, "saved") }},
		"another project has the draft by a link": {after: func(t *testing.T, f removalFolders, _ string) {
			link := filepath.Join(t.TempDir(), "link")
			testutil.FailErr(t, "link the draft", os.Symlink(f.draft, link))
			f.attach(link)
		}, kept: func(f removalFolders) string { return f.draft }},
		"the project itself was saved in its data": {before: func(t *testing.T, f removalFolders, row *project.Project) {
			saved := filepath.Join(f.data, "saved")
			writeWork(t, saved)
			row.IsDraft, row.Roots = false, []project.Root{{Path: saved, Kind: project.RootKindAttached, IsPrimary: true}}
		}, kept: func(f removalFolders) string { return filepath.Join(f.data, "saved") }},
	} {
		t.Run(name, func(t *testing.T) {
			o, reg, id := fixture(t)
			dataDir := t.TempDir()
			managed := ManagedFiles{DataDir: dataDir, Projects: reg}
			o.Managed = managed
			drafts := project.DraftFolders(dataDir, id)
			f := removalFolders{data: project.HostDataDir(dataDir, id), draft: drafts[0], aside: drafts[1], attach: func(folder string) {
				attachProject(reg, folder)
			}}
			unlisted := project.DraftFolders(dataDir, uuid.NewString())[0]
			for _, folder := range []string{f.data, f.draft, f.aside, unlisted} {
				writeWork(t, folder)
			}
			row := reg.rows[id]
			row.IsDraft, row.Roots = true, []project.Root{{Path: f.draft, Kind: project.RootKindDraft, IsPrimary: true}}
			if tc.before != nil {
				tc.before(t, f, row)
			}
			operation := interruptRemoval(t, o, managed, row)
			delete(reg.rows, id)
			if tc.after != nil {
				tc.after(t, f, operation)
			}
			testutil.FailErr(t, "recover interrupted removal", o.Recover(t.Context()))

			receipt, err := o.Result(t.Context(), id, operation)
			testutil.FailErr(t, "read receipt", err)
			want, kept := wire.ManagedFilesStateRemoved, ""
			if tc.kept != nil {
				want, kept = wire.ManagedFilesStateRetained, tc.kept(f)
				requireWork(t, kept)
			}
			if receipt.ManagedFilesState != want {
				t.Errorf("receipt = %s, want %s", receipt.ManagedFilesState, want)
			}
			requireWork(t, unlisted)
			for _, folder := range []string{f.data, f.draft, f.aside} {
				if kept == folder || filepath.Dir(kept) == folder {
					continue
				}
				if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s remains after its removal: %v", folder, err)
				}
			}
		})
	}
}

// A root that cannot be resolved may be anywhere, so the removal stays owed.
func TestRecoveryWaitsWhileARootCannotBeResolved(t *testing.T) {
	o, reg, id := fixture(t)
	dataDir := t.TempDir()
	managed := ManagedFiles{DataDir: dataDir, Projects: reg}
	o.Managed = managed
	draft := project.DraftFolders(dataDir, id)[0]
	writeWork(t, draft)
	file := filepath.Join(t.TempDir(), "file")
	testutil.FailErr(t, "write a file", os.WriteFile(file, nil, 0o600))
	other := attachProject(reg, filepath.Join(file, "below"))
	interruptRemoval(t, o, managed, reg.rows[id])
	delete(reg.rows, id)

	testutil.FailErr(t, "recover", o.Recover(t.Context()))
	requireWork(t, draft)
	delete(reg.rows, other)
	testutil.FailErr(t, "recover again", o.Recover(t.Context()))
	if _, err := os.Lstat(draft); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the owed removal was not finished: %v", err)
	}
}

// interruptRemoval records a removal as the host leaves it when it stops in the middle.
func interruptRemoval(t *testing.T, o *Owner, managed ManagedFiles, row *project.Project) string {
	t.Helper()
	result := wire.ProjectRemovalResult{OperationID: uuid.NewString(), ProjectID: row.ID, ProjectState: "unknown", ManagedFilesState: wire.ManagedFilesStatePending}
	testutil.FailErr(t, "begin removal", o.Store.begin(t.Context(), record{ProjectID: row.ID, Request: "{}", Result: result}))
	testutil.FailErr(t, "prepare removal", managed.Prepare(t.Context(), row, result.OperationID))
	return result.OperationID
}

func attachProject(reg *registry, folder string) string {
	id := uuid.NewString()
	reg.rows[id] = &project.Project{ID: id, Roots: []project.Root{{Path: folder, Kind: project.RootKindAttached}}}
	return id
}

func writeWork(t *testing.T, folder string) {
	t.Helper()
	testutil.FailErr(t, "create "+folder, os.MkdirAll(folder, 0o700))
	testutil.FailErr(t, "write work", os.WriteFile(filepath.Join(folder, "work"), []byte("work"), 0o600))
}

func requireWork(t *testing.T, folder string) {
	t.Helper()
	if body, err := os.ReadFile(filepath.Join(folder, "work")); err != nil || string(body) != "work" {
		t.Errorf("work in %s = %q, %v", folder, body, err)
	}
}
