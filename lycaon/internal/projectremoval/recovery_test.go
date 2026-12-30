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

// The recorded removal is the only proof that a project's files may go.
func TestRecoverRemovesOnlyTheFilesOfTheRecordedProject(t *testing.T) {
	o, reg, id := fixture(t)
	root := t.TempDir()
	managed := ManagedFiles{DataDir: root, Projects: reg}
	o.Managed = managed
	other := uuid.NewString()
	work := func(dir, project string) string { return filepath.Join(root, dir, project, "work") }
	for _, dir := range []string{"projects", "drafts"} {
		for _, project := range []string{id, other} {
			testutil.FailErr(t, "create tree", os.MkdirAll(filepath.Dir(work(dir, project)), 0o700))
			testutil.FailErr(t, "write work", os.WriteFile(work(dir, project), nil, 0o600))
		}
	}
	result := wire.ProjectRemovalResult{OperationID: uuid.NewString(), ProjectID: id, ProjectState: "unknown", ManagedFilesState: wire.ManagedFilesStatePending}
	testutil.FailErr(t, "begin removal", o.Store.begin(t.Context(), record{ProjectID: id, Request: "{}", Result: result}))
	row := reg.rows[id]
	row.IsDraft = true
	row.Roots = []project.Root{{Path: filepath.Dir(work("drafts", id)), IsPrimary: true, Kind: project.RootKindDraft}}
	testutil.FailErr(t, "prepare removal", managed.Prepare(t.Context(), row, result.OperationID))
	delete(reg.rows, id)

	testutil.FailErr(t, "recover interrupted removal", o.Recover(t.Context()))
	for _, dir := range []string{"projects", "drafts"} {
		if _, err := os.Stat(filepath.Dir(work(dir, id))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s of the removed project = %v", dir, err)
		}
		if _, err := os.Stat(work(dir, other)); err != nil {
			t.Errorf("%s of an unlisted project: %v", dir, err)
		}
	}
}

func TestRemovalKeepsSavedOrReplacedDraftWorkspace(t *testing.T) {
	for _, scenario := range []string{"saved", "shared", "replaced before receipt", "replaced before cleanup", "attached during recovery"} {
		t.Run(scenario, func(t *testing.T) {
			o, reg, id := fixture(t)
			base := t.TempDir()
			m := ManagedFiles{DataDir: base, Projects: reg}
			o.Managed = m
			draft := filepath.Join(base, "drafts", id)
			save := func(body string) {
				testutil.FailErr(t, "create workspace", os.MkdirAll(draft, 0o700))
				testutil.FailErr(t, "save work", os.WriteFile(filepath.Join(draft, "work"), []byte(body), 0o600))
			}
			row := reg.rows[id]
			row.Roots = []project.Root{{Path: draft, IsPrimary: true, Kind: project.RootKindAttached}}
			if scenario != "saved" {
				row.IsDraft = true
				row.Roots[0].Kind = project.RootKindDraft
			}
			save("original")
			req := review(t, o, id)
			var result wire.ProjectRemovalResult
			var err error
			want := "original"
			if scenario == "saved" || scenario == "shared" {
				if scenario == "shared" {
					other := uuid.NewString()
					reg.rows[other] = &project.Project{ID: other, Roots: []project.Root{{Path: draft, IsPrimary: true, Kind: project.RootKindAttached}}}
					req = review(t, o, id)
				} else {
					testutil.FailErr(t, "seed matching name", os.WriteFile(filepath.Join(draft, ".removal-"+req.OperationID), nil, 0600))
				}
				result, err = o.Remove(t.Context(), id, req)
				testutil.FailErr(t, "remove saved project", err)
			} else {
				result = wire.ProjectRemovalResult{OperationID: req.OperationID, ProjectID: id, ProjectState: "unknown", ManagedFilesState: wire.ManagedFilesStatePending}
				testutil.FailErr(t, "start removal", o.Store.begin(t.Context(), record{ProjectID: id, Request: "{}", Result: result}))
				testutil.FailErr(t, "prepare removal", m.Prepare(t.Context(), row, req.OperationID))
				delete(reg.rows, id)
				if scenario == "replaced before receipt" {
					state, err := m.Remove(t.Context(), id, req.OperationID, true)
					if _, statErr := os.Stat(draft); err != nil || state != wire.ManagedFilesStateRemoved || !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("original cleanup %v, state %v, stat %v", err, state, statErr)
					}
				} else if scenario == "attached during recovery" {
					other := uuid.NewString()
					reg.rows[other] = &project.Project{ID: other, Roots: []project.Root{{Path: draft, IsPrimary: true, Kind: project.RootKindAttached}}}
				} else {
					testutil.FailErr(t, "move draft", os.Rename(draft, draft+".old"))
				}
				if scenario != "attached during recovery" {
					want = "replacement"
					save(want)
				}
				testutil.FailErr(t, "resume removal", o.Recover(t.Context()))
				result, err = o.Result(t.Context(), id, req.OperationID)
				testutil.FailErr(t, "load receipt", err)
			}
			got, err := os.ReadFile(filepath.Join(draft, "work"))
			if err != nil || string(got) != want || result.ManagedFilesState != wire.ManagedFilesStateRetained {
				t.Fatalf("work %q (%v), want %q retained, got %+v", got, err, want, result)
			}
		})
	}
}
