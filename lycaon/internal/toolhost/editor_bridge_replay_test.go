package toolhost

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type replayingEditorDocsStub struct {
	pythonEditorDocsStub
	applied map[string]int64
}

func (s *replayingEditorDocsStub) ApplyAgentEdit(_ context.Context, _ string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	if s.applied == nil {
		s.applied = map[string]int64{}
	}
	for k, doc := range s.docs {
		if doc.ID != edit.DocumentID {
			continue
		}
		if origRev, ok := s.applied[edit.OperationID]; ok {
			return tools.EditorDocumentApplied{
				Document:          doc,
				Saved:             true,
				Replayed:          true,
				CommittedRevision: origRev,
			}, nil
		}
		doc.Revision++
		doc.Text = edit.Content
		doc.Dirty = false
		doc.Absent = false
		s.docs[k] = doc
		s.applied[edit.OperationID] = doc.Revision
		return tools.EditorDocumentApplied{
			Document:          doc,
			Saved:             true,
			Replayed:          false,
			CommittedRevision: doc.Revision,
		}, nil
	}
	return tools.EditorDocumentApplied{}, tools.ErrEditorDocumentMoved
}

// TestEditorBridgeReplayUsesOriginalRevisionAndRecordsSingleFileEdit verifies
// that replaying PublishDraft with the same OperationID after an intervening
// edit returns the original CommittedRevision (not the intervening writer's
// revision) and records exactly one FileEdit.
func TestEditorBridgeReplayUsesOriginalRevisionAndRecordsSingleFileEdit(t *testing.T) {
	dir := t.TempDir()
	docs := &replayingEditorDocsStub{
		pythonEditorDocsStub: pythonEditorDocsStub{
			docs: map[string]tools.EditorDocumentText{
				"r1/a.txt": {ID: "doc-a", RootID: "r1", Path: "a.txt", Revision: 1, Text: "v1\n"},
			},
		},
	}
	out := &tools.ToolOutput{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", UserTurn: 1, ToolCallID: "call-1"},
		Source: tools.InvocationSource{
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			ProjectSourceBranch: sourcebranch.Trunk,
			ActiveRootID:        "r1",
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "workspace", Path: dir}},
			EditorDocuments:     docs,
		},
		Effects: tools.InvocationEffects{Out: out},
	}
	bridge := newEditorDocumentsBridge(tc)
	base := pythondocuments.DocumentRevision{RootID: "r1", DocumentRevision: "1"}
	opID := "op-deterministic-1"

	rev1, handled, err := bridge.PublishDraft(t.Context(), opID, "r1", "", "a.txt", base, []byte("v2\n"))
	testutil.FailErr(t, "initial PublishDraft", err)
	if !handled || rev1.DocumentRevision != "2" {
		t.Fatalf("initial rev = %+v (handled=%t), want rev 2", rev1, handled)
	}
	if len(out.FileEdits) != 1 {
		t.Fatalf("initial FileEdits = %d, want 1", len(out.FileEdits))
	}

	// Simulate an intervening edit advancing the live document to revision 3.
	intervening := docs.docs["r1/a.txt"]
	intervening.Revision = 3
	intervening.Text = "v3-by-other\n"
	docs.docs["r1/a.txt"] = intervening

	// Replay with the same opID must return original rev "2" and NOT append a second FileEdit.
	revReplay, handled, err := bridge.PublishDraft(t.Context(), opID, "r1", "", "a.txt", base, []byte("v2\n"))
	testutil.FailErr(t, "replay PublishDraft", err)
	if !handled || revReplay.DocumentRevision != "2" {
		t.Fatalf("replay rev = %+v (handled=%t), want original rev 2 (not intervening rev 3)", revReplay, handled)
	}
	if len(out.FileEdits) != 1 {
		t.Fatalf("replay appended duplicate FileEdit: got %d, want 1", len(out.FileEdits))
	}
}
