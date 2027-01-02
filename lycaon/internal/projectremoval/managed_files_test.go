package projectremoval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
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
	m := &limitedRemoval{ManagedFiles: ManagedFiles{DataDir: t.TempDir(), Projects: reg}, failed: true}
	o.Managed = m
	req := review(t, o, id)
	original, staged, err := m.paths(id, req.OperationID)
	testutil.FailErr(t, "identity", err)
	testutil.FailErr(t, "mkdir", os.MkdirAll(original, 0700))
	for _, file := range []string{"first", "second"} {
		testutil.FailErr(t, "seed leaf", os.WriteFile(filepath.Join(original, file), nil, 0600))
	}
	del := o.Delete
	o.Delete = func(ctx context.Context, removal Removal) error {
		r, found, err := o.Store.read(ctx, req.OperationID)
		if err != nil || !found || r.Result.ManagedFilesState != "pending" {
			t.Fatalf("missing durable cleanup before delete: %+v %v", r, err)
		}
		if ctx, err = removal.Gate.EnterPointOfNoReturn(ctx); err != nil {
			return err
		}
		return del(ctx, removal)
	}
	result, err := o.Remove(t.Context(), id, req)
	testutil.FailErr(t, "remove", err)
	if result.ProjectState != "deleted" || result.ManagedFilesState != "pending" || result.CleanupState != "not_requested" {
		t.Fatalf("partial receipt: %+v", result)
	}
	testutil.FailErr(t, "verify remaining leaf", func() error { _, err := os.Stat(filepath.Join(staged, "second")); return err }())
	m.failed = false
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

func TestRemovalCleansWhatWorkWritesWhileTheProjectIsRemoved(t *testing.T) {
	for _, tc := range []struct{ name, when string }{
		{"before the point of no return", "before"},
		{"after the point of no return", "after"},
		{"once the project is deleted", "deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, reg, id := fixture(t)
			m := ManagedFiles{DataDir: t.TempDir(), Projects: reg}
			o.Managed = m
			req := review(t, o, id)
			original, _, err := m.paths(id, req.OperationID)
			testutil.FailErr(t, "identity", err)
			write := func(when string) {
				if when != tc.when {
					return
				}
				testutil.FailErr(t, "work uses the folder", os.MkdirAll(original, 0700))
				testutil.FailErr(t, "work writes", os.WriteFile(filepath.Join(original, "scan"), nil, 0600))
			}
			del := o.Delete
			o.Delete = func(ctx context.Context, removal Removal) error {
				write("before")
				ctx, err := removal.Gate.EnterPointOfNoReturn(ctx)
				if err != nil {
					return err
				}
				write("after")
				if err := del(ctx, removal); err != nil {
					return err
				}
				write("deleted")
				return nil
			}
			result, err := o.Remove(t.Context(), id, req)
			testutil.FailErr(t, "remove", err)
			if result.ManagedFilesState != wire.ManagedFilesStateRemoved {
				t.Fatalf("managed files = %q, want removed", result.ManagedFilesState)
			}
			if _, err := os.Stat(original); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("managed folder after removal: %v", err)
			}
		})
	}
}

func TestManagedCleanupLeavesReplacementAndExternalTargetIntact(t *testing.T) {
	o, reg, id := fixture(t)
	m := ManagedFiles{DataDir: t.TempDir(), Projects: reg}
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
	m := ManagedFiles{DataDir: t.TempDir(), Projects: &registry{}}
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
