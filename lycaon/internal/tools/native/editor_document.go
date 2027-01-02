package native

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// Retry when a client draft advances between the tool's read and write.
const editorDocumentRetries = 3

// Mutations start from the text delivered to the agent, within the mutation
// budget so every replaced state stays retained and restorable.
func loadAgentSourceText(ctx context.Context, tool string, tctx tools.ToolContext, resolved projectpaths.Resolved) (sourceview.Text, error) {
	st, err := sourceview.LoadText(ctx, tool, sourceview.AccessMutate, tctx, resolved)
	if err != nil {
		return sourceview.Text{}, err
	}
	return agentReadText(ctx, tctx, resolved, st)
}

// loadReplacedText reads the text that a whole-file replacement overwrites. An
// edit merges into text the chat has not read; a replacement would lose that
// text, so it needs a read of the current one.
func loadReplacedText(ctx context.Context, tool string, tctx tools.ToolContext, resolved projectpaths.Resolved) (sourceview.Text, error) {
	current, err := sourceview.LoadText(ctx, tool, sourceview.AccessMutate, tctx, resolved)
	if err != nil {
		return sourceview.Text{}, err
	}
	read, err := agentReadText(ctx, tctx, resolved, current)
	if err != nil || current.Editor == nil || current.Editor.Absent {
		return read, err
	}
	if read.Editor.Text != current.Editor.Text {
		return sourceview.Text{}, editorReadRequired(resolved, current.Editor.ID)
	}
	return current, nil
}

func editorReadRequired(resolved projectpaths.Resolved, documentID string) error {
	return &toolrejection.ToolReject{Code: policycode.EditorDocumentReadRequired, Data: map[string]any{"path": resolved.DisplayPath, "document_id": documentID}}
}

// agentReadText returns st as the chat last read it.
func agentReadText(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, st sourceview.Text) (sourceview.Text, error) {
	if st.Editor == nil {
		return st, nil
	}
	documents, _, ok := sourceview.DocumentsFor(tctx, resolved)
	if !ok {
		return sourceview.Text{}, &toolrejection.ToolReject{Code: policycode.EditorDocumentChanging, Data: map[string]any{"path": resolved.DisplayPath}}
	}
	base, err := documents.AgentReadBase(ctx, tctx.Identity.ProjectID, tctx.Identity.SessionID, st.Editor.ID, tctx.Source.EditorReadBases)
	if errors.Is(err, tools.ErrEditorReadRequired) {
		return sourceview.Text{}, editorReadRequired(resolved, st.Editor.ID)
	}
	if err != nil && base.ID == "" {
		return sourceview.Text{}, err
	}
	return sourceview.Text{Content: base.Text, Editor: &base}, nil
}

// landing reports where an edit's bytes ended up.
type landing struct {
	change string
	// editor is true when the edit landed in the open document.
	editor bool
	// saved is true when the file on disk holds the edit.
	saved bool
	// recreated is true when the save brought back a file that had been deleted.
	recreated bool
	// heldVersionID addresses the retained state holding an unsaved edit.
	heldVersionID string
	// publicationError is why the file could not be written; nil when the
	// edit is withheld for a diverged file.
	publicationError error
	// remainder is the aside path where the earlier version stayed on disk when
	// the save landed but the final unlink failed.
	remainder string
	// documentID, acceptedRevision and publishedSHA256 identify a pinned
	// write's accepted document revision and the bytes the file holds.
	documentID       string
	acceptedRevision int64
	publishedSHA256  string
}

// note is the receipt line stating the landing when it was not a plain file
// write. An unsaved landing says the disk still holds other bytes.
func (l landing) note() string {
	return strings.TrimSpace(l.change + "\n" + l.publicationNote())
}

func (l landing) publicationNote() string {
	switch {
	case !l.editor:
		return ""
	case l.saved && l.recreated:
		return "Applied in the shared editor document and saved; the file had been deleted on disk and this save recreated it."
	case l.saved:
		if l.remainder != "" {
			return "Applied in the shared editor document and saved. The earlier version stayed on disk at " + l.remainder + " because the final unlink failed."
		}
		return "Applied in the shared editor document and saved."
	}
	note := "Applied in the shared editor document, where the person sees it; not saved to disk"
	if l.publicationError != nil {
		note += ": publication failed (" + l.publicationError.Error() + ")"
	} else {
		note += ": the file changed outside the editor, so the edit waits for the person's merge"
	}
	note += ". The file on disk still holds its earlier content: external commands and tests read disk until the document is saved, while built-in file tools and native commands read the unsaved editor text."
	if l.heldVersionID != "" {
		note += " The edit is retained as version " + l.heldVersionID + "."
	}
	return note
}

type editorTextProposal struct {
	Authored, Reviewed string
	// Replaces means that the text becomes the whole document, never a merge.
	Replaces bool
}

// landEditedText updates the source document or file. It is the final
// content guard: review gates can change the text a tool proposed.
// A changed document returns ErrEditorDocumentMoved before writing.
func landEditedText(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, tool string, resolved projectpaths.Resolved, st sourceview.Text, proposal editorTextProposal) (landing, error) {
	newContent := proposal.Reviewed
	if err := guardMutationContent(tool, resolved.DisplayPath, newContent); err != nil {
		return landing{}, err
	}
	if st.Editor == nil {
		after, err := sourceview.EncodeText(tool, resolved.DisplayPath, st.Disk, newContent)
		if err != nil {
			return landing{}, err
		}
		var beforeRaw []byte
		baseSHA := ""
		if st.Disk != nil {
			beforeRaw = st.Disk.RawBytes()
			baseSHA = st.Disk.RawSHA256()
		}
		if err := applyAgentFile(ctx, tctx, checked, resolvedMutationTarget(resolved), after, beforeRaw, baseSHA); err != nil {
			return landing{}, err
		}
		reportLandedEditorConfig(ctx, tctx, resolved, st, newContent)
		if documents, address, ok := sourceview.DocumentsFor(tctx, resolved); ok {
			if branch, berr := tctx.SourceBranch(address.RootID); berr == nil {
				// The written text is the agent's own; this response can edit from it.
				if doc, ok, err := documents.OpenDocument(ctx, tctx.Identity.ProjectID, branch, address.RootID, address.Path); err == nil && ok {
					documents.AdvanceAgentRead(tctx.Identity.ProjectID, tctx.Identity.SessionID, tctx.Source.EditorReadBases,
						tools.EditorDocumentEdit{DocumentID: doc.ID, Content: newContent}, doc)
				}
			}
		}
		return landing{change: mutationContext(st.Content, newContent)}, nil
	}
	documents, _, ok := sourceview.DocumentsFor(tctx, resolved)
	if !ok {
		return landing{}, &toolrejection.ToolReject{Code: policycode.EditorDocumentChanging, Data: map[string]any{"path": resolved.DisplayPath}}
	}

	if err := admitDocumentEdit(checked, resolved.Abs); err != nil {
		return landing{}, err
	}
	edit := tools.EditorDocumentEdit{DocumentID: st.Editor.ID, ExpectedRevision: st.Editor.Revision, Content: newContent,
		OperationID: uuid.NewString(), SessionID: tctx.Identity.SessionID, Turn: tctx.Identity.UserTurn, ToolCallID: tctx.Identity.ToolCallID, ToolName: tool}
	previews, err := documents.PreviewAgentEdits(ctx, tctx.Identity.ProjectID, []tools.EditorDocumentEdit{edit})
	if err != nil {
		return landing{}, err
	}
	preview := previews[0]
	if proposal.Replaces && !st.Editor.Absent && preview.Before.Text != st.Editor.Text {
		return landing{}, tools.ErrEditorDocumentMoved
	}
	change := editorFileChange(tctx, documentEditTarget(resolved), preview)
	if err := tctx.ReviewFileChanges(ctx, change); err != nil {
		tctx.WithholdFileDelivery(ctx)
		return landing{}, err
	}
	delivery, err := tctx.PrepareFileDelivery(ctx)
	if err != nil {
		return landing{}, err
	}
	edit.ReviewedRevision = preview.Before.Revision
	applied, err := documents.ApplyAgentEdit(ctx, tctx.Identity.ProjectID, edit)
	keepEditorReservation(tctx, resolved.Abs, err)
	if err != nil {
		return landing{}, err
	}
	checked.Report(context.WithoutCancel(ctx), tctx)
	sourceview.ReportRemainder(tctx, resolved.DisplayPath, applied.Remainder)
	delivery.Commit(ctx)
	readEdit := edit
	readEdit.Content = proposal.Authored
	documents.AdvanceAgentRead(tctx.Identity.ProjectID, tctx.Identity.SessionID, tctx.Source.EditorReadBases, readEdit, applied.Document)
	tctx.RecordModelAuthoredCredentials(ctx, resolved.Abs, []byte(newContent))
	recordLandedDocument(tctx, resolved.Abs, applied.Document)
	reportLandedEditorConfig(ctx, tctx, resolved, st, newContent)
	return landing{change: mutationContext(preview.Before.Text, applied.Document.Text), editor: true, saved: applied.Saved, recreated: st.Editor.Absent && applied.Saved,
		heldVersionID: applied.HeldVersionID, publicationError: applied.PublicationError, remainder: applied.Remainder,
		documentID: applied.Document.ID, acceptedRevision: applied.Document.Revision}, nil
}

// Retrying can refresh a prepared review while retaining the same agent read.
// Persistent anchor conflicts return to the agent for another read.
func retryEditorOperation[T any](ctx context.Context, path string, body func() (T, error)) (T, error) {
	var out T
	var zero T
	var err error
	for attempt := 0; attempt < editorDocumentRetries; attempt++ {
		out, err = body()
		if !errors.Is(err, tools.ErrEditorDocumentMoved) {
			return out, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return zero, ctxErr
		}
	}
	return zero, &toolrejection.ToolReject{
		Code: policycode.EditorDocumentChanging,
		Data: map[string]any{"path": path, "attempts": editorDocumentRetries},
	}
}

// DocumentEditTarget names the file an open document edit changes: its root,
// the path the review shows and the path on disk.
type DocumentEditTarget struct {
	RootID, Path, Abs string
}

func documentEditTarget(resolved projectpaths.Resolved) DocumentEditTarget {
	return DocumentEditTarget{RootID: resolved.Root.ID, Path: resolved.DisplayPath, Abs: resolved.Abs}
}

func admitDocumentEdit(checked sourceview.Checked, path string) error {
	return checked.Admit(sourceview.Effect{Path: path, Op: api.SourceChangeOpWrite})
}

// ApplyReviewedDocumentEdit reviews a program's edit of an open document and
// applies exactly what was reviewed. admit runs after the review, immediately
// before the edit reaches the document. An edit the document already holds under
// its operation ID was reviewed when it was accepted, and returns that result.
func ApplyReviewedDocumentEdit(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, documents tools.EditorDocuments, target DocumentEditTarget, edit tools.EditorDocumentEdit, admit func() error) (tools.EditorDocumentPreview, tools.EditorDocumentApplied, error) {
	if err := admitDocumentEdit(checked, target.Abs); err != nil {
		return tools.EditorDocumentPreview{}, tools.EditorDocumentApplied{}, err
	}
	previews, err := documents.PreviewAgentEdits(ctx, tctx.Identity.ProjectID, []tools.EditorDocumentEdit{edit})
	if err != nil {
		return tools.EditorDocumentPreview{}, tools.EditorDocumentApplied{}, err
	}
	preview := previews[0]
	if !preview.Accepted {
		if err := tctx.ReviewFileChanges(ctx, editorFileChange(tctx, target, preview)); err != nil {
			return preview, tools.EditorDocumentApplied{}, err
		}
		// The review fences the revision it previewed; typing after the capture
		// is already anchored in that preview.
		edit.ReviewedRevision = preview.Before.Revision
	}
	if err := admit(); err != nil {
		return preview, tools.EditorDocumentApplied{}, err
	}
	applied, err := documents.ApplyAgentEdit(ctx, tctx.Identity.ProjectID, edit)
	keepEditorReservation(tctx, target.Abs, err)
	if err != nil {
		return preview, tools.EditorDocumentApplied{}, err
	}
	checked.Report(context.WithoutCancel(ctx), tctx)
	sourceview.ReportRemainder(tctx, target.Path, applied.Remainder)
	tctx.RecordModelAuthoredCredentials(ctx, target.Abs, []byte(edit.Content))
	recordLandedDocument(tctx, target.Abs, applied.Document)
	return preview, applied, nil
}

// PublishReviewedDocumentEdit is ApplyReviewedDocumentEdit for a caller whose
// edit succeeds only on disk. An UnpublishedWrite comes with the applied edit.
func PublishReviewedDocumentEdit(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, documents tools.EditorDocuments, target DocumentEditTarget, edit tools.EditorDocumentEdit, admit func() error) (tools.EditorDocumentApplied, error) {
	_, applied, err := ApplyReviewedDocumentEdit(ctx, tctx, checked, documents, target, edit, admit)
	if err != nil {
		return applied, err
	}
	_, err = requirePublished(WriteResult{Path: target.Path, Accepted: true, Saved: applied.Saved, HeldVersionID: applied.HeldVersionID,
		PublicationError: applied.PublicationError, DocumentID: applied.Document.ID, AcceptedRevision: applied.CommittedRevision}, nil)
	return applied, err
}

// PreviewDocumentEdit describes an edit of an open document for a review that
// covers more than this edit. The edit applies only to the revision it is
// pinned to.
func PreviewDocumentEdit(ctx context.Context, tctx tools.ToolContext, documents tools.EditorDocuments, target DocumentEditTarget, edit tools.EditorDocumentEdit) (tools.FileChange, error) {
	previews, err := documents.PreviewAgentEdits(ctx, tctx.Identity.ProjectID, []tools.EditorDocumentEdit{edit})
	if err != nil {
		return tools.FileChange{}, err
	}
	return editorFileChange(tctx, target, previews[0]), nil
}

// keepEditorReservation keeps the file reserved unless the document moved on,
// which applies nothing.
func keepEditorReservation(tctx tools.ToolContext, path string, err error) {
	if !errors.Is(err, tools.ErrEditorDocumentMoved) {
		keepWorkerReservation(tctx, path)
	}
}

func editorFileChange(tctx tools.ToolContext, target DocumentEditTarget, preview tools.EditorDocumentPreview) tools.FileChange {
	return tools.FileChange{Path: target.Abs, Preview: api.ApprovalFileChange{
		Path: target.Path, RootID: target.RootID, Operation: string(api.SourceChangeOpWrite),
		// The review carries the reference the call named, never the value it resolves.
		Before: tctx.Effects.Secrets.ReferenceEchoes(preview.Before.Text), After: tctx.Effects.Secrets.ReferenceEchoes(preview.After),
		BeforeSHA256: preview.Before.SHA256, AfterSHA256: preview.AfterSHA256,
		BeforeBytes: preview.BeforeBytes, AfterBytes: preview.AfterBytes,
	}}
}
