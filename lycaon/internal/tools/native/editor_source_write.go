package native

import (
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// RecordEditorSourceWrite takes both versions from the editor's acceptance
// boundary. The disk base may predate human edits to the same document.
func RecordEditorSourceWrite(tc tools.ToolContext, rootID, path string, branch sourcebranch.ID, before tools.EditorDocumentText, applied tools.EditorDocumentApplied) {
	out := tc.Effects.Out
	if out == nil || tc.Host.SourceNavDisabled {
		return
	}
	root, ok := projectroot.RootRefByID(tc.Source.Roots, rootID)
	if !ok || rootID == "" || root.External || root.Outside || rootID == projectroot.VirtualScratchLabel {
		return
	}
	expected, err := tc.SourceBranch(rootID)
	after := applied.Document
	beforeAbsent := before.Absent && !before.Dirty && before.Text == ""
	// A conflict may retain an accepted draft without a publication error.
	// A held revision cannot complete an earlier chain of visible writes.
	if err != nil || expected != branch || branch.IsWorker() ||
		!applied.Saved || applied.PublicationError != nil || applied.HeldVersionID != "" ||
		after.Dirty || after.Diverged || after.Absent || after.SHA256 != after.BaseSHA256 ||
		(!beforeAbsent && before.SHA256 == "") || before.ID == "" || before.ID != after.ID || before.RootID != rootID || after.RootID != rootID ||
		path == "" || before.Path != path || after.Path != path || after.SHA256 == "" ||
		len(before.Text) > sourcenav.MaxRevisionBytes || len(after.Text) > sourcenav.MaxRevisionBytes {
		out.DiscardSourceWrites()
		return
	}
	viewID := branch.String()
	if branch == sourcebranch.Trunk {
		viewID = "primary"
	}
	id := strings.TrimSpace(tc.Invocation.ID)
	if id == "" {
		id = strings.TrimSpace(tc.Identity.ToolCallID)
	}
	out.RecordSourceWrite(id, guidance.SourceNavCommittedWrite{
		RootID: rootID, ViewID: viewID, Path: path, BeforeRevision: before.SHA256, AfterRevision: after.SHA256,
		BeforeAbsent: beforeAbsent,
		BeforeBytes:  []byte(before.Text), AfterBytes: []byte(after.Text),
	})
}

func recordReviewedSourceWrite(tc tools.ToolContext, resolved projectpaths.Resolved, preview tools.EditorDocumentPreview, applied tools.EditorDocumentApplied) {
	if tc.Effects.Out == nil || tc.Host.SourceNavDisabled || resolved.External {
		return
	}
	branch, err := tc.SourceBranch(resolved.Root.ID)
	if err != nil || preview.AfterSHA256 != applied.Document.SHA256 {
		tc.Effects.Out.DiscardSourceWrites()
		return
	}
	RecordEditorSourceWrite(tc, resolved.Root.ID, resolved.ScopeRel, branch, preview.Before, applied)
}
