package native

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubPendingJournal struct {
	id  string
	err error
}

func (s stubPendingJournal) ID() string                          { return s.id }
func (s stubPendingJournal) Finish(context.Context, error) error { return s.err }

func TestRecordSourceNavCommittedWriteHandlesRenameAndFailure(t *testing.T) {
	rootDir := t.TempDir()
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-mut"},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{
				ID:   "r1",
				Path: rootDir,
			}},
		},
		Effects: tools.InvocationEffects{Out: out},
	}

	fromAbs := filepath.Join(rootDir, "old.go")
	toAbs := filepath.Join(rootDir, "new.go")
	bodyA := []byte("package demo\nfunc A() {}\n")
	bodyB := []byte("package demo\nfunc B() {}\n")

	// 1. Rename inside root records deletion on old.go and create on new.go.
	recordSourceNavCommittedWrite(tc, agentMutation{
		Op:          api.SourceChangeOpRename,
		FromAbsPath: fromAbs,
		AbsPath:     toAbs,
		After:       bodyA,
		AfterSHA256: "shaA",
	})
	writes := out.Facts.SourceNav.Writes
	if len(writes) != 2 {
		t.Fatalf("expected 2 source-nav writes for rename, got %d: %+v", len(writes), writes)
	}
	if writes[0].Path != "old.go" || !writes[0].AfterAbsent || writes[0].BeforeRevision != "shaA" {
		t.Fatalf("unexpected rename-from record: %+v", writes[0])
	}
	if writes[1].Path != "new.go" || !writes[1].BeforeAbsent || writes[1].AfterRevision != "shaA" {
		t.Fatalf("unexpected rename-to record: %+v", writes[1])
	}

	// 2. Rename replacing an existing file records before revision on destination.
	out.Facts.SourceNav.Writes = nil
	recordSourceNavCommittedWrite(tc, agentMutation{
		Op:           api.SourceChangeOpRename,
		FromAbsPath:  fromAbs,
		AbsPath:      toAbs,
		Before:       bodyB,
		BeforeSHA256: "shaB",
		After:        bodyA,
		AfterSHA256:  "shaA",
	})
	writes = out.Facts.SourceNav.Writes
	if len(writes) != 2 || writes[1].BeforeAbsent || writes[1].BeforeRevision != "shaB" || writes[1].AfterRevision != "shaA" {
		t.Fatalf("unexpected rename-replace records: %+v", writes)
	}

	// 3. Failed journal.Finish (even when effectErr == nil) records a discontinuity marker, NOT a committed write.
	out.Facts.SourceNav.Writes = nil
	err := finishAgentMutation(t.Context(), tc, agentMutation{
		Op:           api.SourceChangeOpWrite,
		AbsPath:      toAbs,
		Before:       bodyA,
		BeforeSHA256: "shaA",
		After:        bodyB,
		AfterSHA256:  "shaB",
	}, stubPendingJournal{id: "j1", err: errors.New("ledger commit failed")}, nil)
	if err == nil {
		t.Fatalf("expected error from failed journal.Finish")
	}
	writes = out.Facts.SourceNav.Writes
	if len(writes) != 1 || writes[0].Path != "new.go" || writes[0].AfterRevision != "" || writes[0].AfterAbsent {
		t.Fatalf("expected discontinuity marker on failed commit, got %+v", writes)
	}

	// 4. Directory rename discards pending source writes so stale paths cannot emit notes.
	recordSourceNavCommittedWrite(tc, agentMutation{
		Op:          api.SourceChangeOpRename,
		FromAbsPath: filepath.Join(rootDir, "pkg"),
		AbsPath:     filepath.Join(rootDir, "pkg2"),
		IsDir:       true,
	})
	if len(out.Facts.SourceNav.Writes) != 0 {
		t.Fatalf("expected directory rename to discard pending writes, got %+v", out.Facts.SourceNav.Writes)
	}
}
