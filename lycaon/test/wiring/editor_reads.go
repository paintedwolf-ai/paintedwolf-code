package wiring

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/testutil"
)

// SeedDeliveredEditorReads models prior chat reads in fixtures that exercise a
// downstream write boundary. Tests of read delivery use the real read tool.
func (h *Harness) SeedDeliveredEditorReads(t *testing.T, sessionID string, paths ...string) {
	t.Helper()
	ctx := t.Context()
	sess, err := h.Store.Sessions.Get(ctx, sessionID)
	testutil.FailErr(t, "load session for delivered reads", err)
	call, err := h.Sessions.Manager.ToolContext.Build(ctx, sess, "implement", inject.Machine{})
	testutil.FailErr(t, "build tool context for delivered reads", err)
	root := call.Source.ActiveRootID
	branch, err := call.SourceBranch(root)
	testutil.FailErr(t, "resolve document branch", err)
	docs := call.Source.EditorDocuments
	for _, path := range paths {
		doc, open, err := docs.OpenDocument(ctx, sess.ProjectID, branch, root, path)
		testutil.FailErr(t, "open "+path, err)
		if !open {
			t.Fatalf("fixture path %q has no shared document", path)
		}
		docs.RememberAgentRead(sess.ProjectID, sessionID, doc)
	}
}
