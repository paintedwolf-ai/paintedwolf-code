package projectremoval

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type limitedRemoval struct {
	ManagedFiles
	attempts int
	failed   bool
}

func (m *limitedRemoval) Remove(ctx context.Context, id, operation string, projectDeleted bool) (wire.ManagedFilesState, error) {
	m.attempts++
	if m.failed {
		original, staged, err := m.paths(id, operation)
		if err != nil {
			return "pending", err
		}
		if _, err := os.Lstat(staged); errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(staged), 0700); err != nil {
				return "pending", err
			}
			if err := os.Rename(original, staged); err != nil {
				return "pending", err
			}
			if err := os.Remove(filepath.Join(staged, "first")); err != nil {
				return "pending", err
			}
		}
		return "pending", fmt.Errorf("clean remaining leaves: %w", syscall.EMFILE)
	}
	return m.ManagedFiles.Remove(ctx, id, operation, projectDeleted)
}
func TestManagedCleanupPersistsAfterPartialRemoval(t *testing.T) {
	o, reg, id := fixture(t)
	m := &limitedRemoval{ManagedFiles: ManagedFiles{DataDir: t.TempDir(), Projects: o.Projects}, failed: true}
	o.Managed = m
	req := review(t, o, id)
	original, staged, err := m.paths(id, req.OperationID)
	testutil.FailErr(t, "identity", err)
	testutil.FailErr(t, "mkdir", os.MkdirAll(original, 0700))
	for _, file := range []string{"first", "second"} {
		testutil.FailErr(t, "seed leaf", os.WriteFile(filepath.Join(original, file), nil, 0600))
	}
	del := o.Delete
	o.Delete = func(ctx context.Context, id string, request wire.ProjectRemovalRequest, progress func(wire.ProjectRemovalProgress)) error {
		r, found, err := o.Store.read(ctx, req.OperationID)
		if err != nil || !found || r.Result.ManagedFilesState != "pending" {
			t.Fatalf("missing durable cleanup before delete: %+v %v", r, err)
		}
		return del(ctx, id, request, progress)
	}
	result, err := o.Remove(t.Context(), id, req)
	testutil.FailErr(t, "remove", err)
	if result.ProjectState != "deleted" || result.ManagedFilesState != "pending" || result.CleanupState != "not_requested" {
		t.Fatalf("partial receipt: %+v", result)
	}
	testutil.FailErr(t, "verify remaining leaf", func() error { _, err := os.Stat(filepath.Join(staged, "second")); return err }())
	m.failed = false
	reg.listError = syscall.EMFILE
	testutil.FailErr(t, "recover with unreadable registry", o.Recover(t.Context()))
	pending, found, err := o.Store.read(t.Context(), req.OperationID)
	if err != nil || !found || pending.Result.ManagedFilesState != wire.ManagedFilesStatePending {
		t.Fatalf("transient failure lost pending cleanup: %+v, %v", pending, err)
	}
	for _, name := range []string{staged + ".json", filepath.Join(staged, "second")} {
		if _, err := os.Stat(name); err != nil {
			t.Fatalf("lost %q during failed recovery: %v", name, err)
		}
	}
	reg.listError = nil
	testutil.FailErr(t, "recover cleanup", o.Recover(t.Context()))
	after := m.attempts
	testutil.FailErr(t, "repeat recovery", o.Recover(t.Context()))
	result, err = o.Result(t.Context(), id, req.OperationID)
	testutil.FailErr(t, "receipt", err)
	if result.ManagedFilesState != "removed" || after != m.attempts {
		t.Fatalf("replayed cleanup: %+v calls=%d/%d", result, after, m.attempts)
	}
	if _, err = os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged directory: %v", err)
	}
}

func TestManagedCleanupLeavesReplacementAndExternalTargetIntact(t *testing.T) {
	m := ManagedFiles{DataDir: t.TempDir()}
	o, reg, id := fixture(t)
	m.Projects = reg
	req := review(t, o, id)
	original, _, err := m.paths(id, req.OperationID)
	testutil.FailErr(t, "paths", err)
	testutil.FailErr(t, "original", os.MkdirAll(original, 0700))
	testutil.FailErr(t, "mark", m.Prepare(t.Context(), reg.rows[id], req.OperationID))
	testutil.FailErr(t, "move original", os.Rename(original, original+".old"))
	testutil.FailErr(t, "create replacement", os.Mkdir(original, 0700))
	state, err := m.Remove(t.Context(), id, req.OperationID, true)
	testutil.FailErr(t, "refuse replacement", err)
	if state != "retained" {
		t.Fatalf("replacement state: %s", state)
	}
	req.OperationID = uuid.NewString()
	testutil.FailErr(t, "prepare before alias", m.Prepare(t.Context(), reg.rows[id], req.OperationID))
	testutil.FailErr(t, "remove empty replacement", os.Remove(original))
	outside := t.TempDir()
	testutil.FailErr(t, "symlink replacement", os.Symlink(outside, original))
	state, err = m.Remove(t.Context(), id, req.OperationID, true)
	testutil.FailErr(t, "refuse outside", err)
	if state != "retained" {
		t.Fatalf("symlink state: %s", state)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside changed: %v", err)
	}
}

func TestManagedCleanupRefusesInvalidInputsCanceledContextAndNonRegularMarker(t *testing.T) {
	m := ManagedFiles{DataDir: t.TempDir()}
	projID := uuid.NewString()
	opID := uuid.NewString()

	if state, err := m.Remove(t.Context(), "../bad", opID, true); err == nil || state != wire.ManagedFilesStatePending {
		t.Fatalf("invalid project id = (%q, %v), want pending + error", state, err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if state, err := m.Remove(canceled, projID, opID, true); !errors.Is(err, context.Canceled) || state != wire.ManagedFilesStatePending {
		t.Fatalf("canceled context = (%q, %v), want pending + context.Canceled", state, err)
	}

	missingBase := ManagedFiles{DataDir: filepath.Join(t.TempDir(), "missing")}
	if state, err := missingBase.Remove(t.Context(), projID, opID, true); err == nil || state != wire.ManagedFilesStatePending {
		t.Fatalf("missing base dir = (%q, %v), want pending + error", state, err)
	}

	markerOpID := uuid.NewString()
	original, _, err := m.paths(projID, markerOpID)
	testutil.FailErr(t, "paths", err)
	testutil.FailErr(t, "mkdir original", os.MkdirAll(filepath.Join(original, ".removal-"+markerOpID), 0o700))
	if state, err := m.Remove(t.Context(), projID, markerOpID, true); err != nil || state != wire.ManagedFilesStateRetained {
		t.Fatalf("non-regular marker = (%q, %v), want retained + nil", state, err)
	}
}

func TestCleanupRechecksTheStagedDirectoryOnEveryPass(t *testing.T) {
	for _, scenario := range []string{"replaced", "legacy marker", "lost generation", "project retained"} {
		t.Run(scenario, func(t *testing.T) {
			o, reg, id := fixture(t)
			m := ManagedFiles{DataDir: t.TempDir(), Projects: reg}
			req := review(t, o, id)
			original, staged, err := m.paths(id, req.OperationID)
			testutil.FailErr(t, "paths", err)
			testutil.FailErr(t, "create data", os.MkdirAll(original, 0700))
			work := original
			if scenario == "legacy marker" {
				testutil.FailErr(t, "old marker", os.WriteFile(filepath.Join(original, ".removal-"+req.OperationID), nil, 0600))
			} else {
				testutil.FailErr(t, "prepare", m.Prepare(t.Context(), reg.rows[id], req.OperationID))
			}
			if scenario == "replaced" {
				testutil.FailErr(t, "move aside", os.Rename(original, staged))
				testutil.FailErr(t, "keep original", os.Rename(staged, staged+".old"))
				testutil.FailErr(t, "replace", os.Mkdir(staged, 0700))
				work = staged
			}
			if scenario == "lost generation" {
				content := []byte(fmt.Sprintf(`{"project_id":%q,"data":"1:2"}`, id))
				testutil.FailErr(t, "old identity", os.WriteFile(staged+".json", content, 0600))
			}
			file := filepath.Join(work, "work")
			testutil.FailErr(t, "write", os.WriteFile(file, []byte("keep"), 0600))
			deleted := scenario != "project retained"
			if deleted {
				delete(reg.rows, id)
			}
			state, err := m.Remove(t.Context(), id, req.OperationID, deleted)
			testutil.FailErr(t, "recover", err)
			body, err := os.ReadFile(file)
			if state != wire.ManagedFilesStateRetained || err != nil || string(body) != "keep" {
				t.Fatalf("retained work %q, %v, state %v", body, err, state)
			}
			if _, err := os.Stat(staged + ".json"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("proof still present: %v", err)
			}
		})
	}
}
