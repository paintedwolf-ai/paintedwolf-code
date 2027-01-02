package toolhost

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
)

// editorDocumentsBridge adapts Painted Wolf's live tools.EditorDocuments
// service onto pythondocuments.EditorBridge so Portable Python guests read
// unsaved editor drafts and publish revision-checked edits through the editor.
type editorDocumentsBridge struct {
	tc        tools.ToolContext
	docs      tools.EditorDocuments
	projectID string
	sessionID string
	turn      int
	callID    string
	dirs      map[editorRootKey]string
	// started holds the revisions of the documents when the program started.
	started map[string]int64
	// startErr is why they could not be read.
	startErr error
	// taken reports what the reviewed changes take away once they are published.
	taken *sourceview.Pending
}

type editorRootKey struct{ id, branch string }

var _ pythondocuments.EditorBridge = (*editorDocumentsBridge)(nil)

// NewEditorDocumentsBridge adapts tc's live EditorDocuments service onto
// pythondocuments.EditorBridge, returning nil when no editor service is attached.
func NewEditorDocumentsBridge(ctx context.Context, tc tools.ToolContext, roots []pythondocuments.HostRootConfig) pythondocuments.EditorBridge {
	return newEditorDocumentsBridge(ctx, tc, roots).bridge()
}

func newEditorDocumentsBridge(ctx context.Context, tc tools.ToolContext, roots []pythondocuments.HostRootConfig) *editorDocumentsBridge {
	docs, ok := tools.ProjectDocuments(tc)
	if !ok || docs == nil {
		return nil
	}
	dirs := make(map[editorRootKey]string, len(roots))
	for _, root := range roots {
		dirs[editorRootKey{id: root.ID, branch: root.Branch}] = root.Dir
	}
	started, startErr := docs.DocumentRevisions(ctx, tc.Identity.ProjectID)
	return &editorDocumentsBridge{
		started:   started,
		startErr:  startErr,
		dirs:      dirs,
		tc:        tc,
		docs:      docs,
		projectID: tc.Identity.ProjectID,
		sessionID: tc.Identity.SessionID,
		turn:      tc.Identity.UserTurn,
		callID:    tc.Identity.ToolCallID,
	}
}

func (b *editorDocumentsBridge) StatDraft(ctx context.Context, rootID, branch, relPath string) (pythondocuments.EditorDraft, bool, error) {
	if b == nil || b.docs == nil {
		return pythondocuments.EditorDraft{}, false, nil
	}
	var unsaved string
	err := b.docs.VisitUnsavedDocuments(ctx, b.projectID, sourcebranch.ID(branch), rootID, relPath, false, func(state tools.EditorDocumentState) error {
		unsaved = state.ID
		return nil
	})
	if err != nil || unsaved == "" {
		return pythondocuments.EditorDraft{}, false, err
	}
	draft, err := b.draft(ctx, unsaved)
	draft.Bytes = nil
	return draft, err == nil, err
}

// draft is the document as the file that a save of it writes.
func (b *editorDocumentsBridge) draft(ctx context.Context, documentID string) (pythondocuments.EditorDraft, error) {
	file, err := b.docs.DraftFile(ctx, b.projectID, documentID, 0)
	if err != nil {
		return pythondocuments.EditorDraft{}, err
	}
	doc := file.Document
	return pythondocuments.EditorDraft{
		DocumentID: doc.ID,
		Revision:   doc.Revision,
		Size:       int64(len(file.Bytes)),
		Bytes:      file.Bytes,
		BaseSHA256: doc.BaseSHA256,
		Unsaved:    !doc.IsItsFile,
		Absent:     doc.Absent,
	}, nil
}

func (b *editorDocumentsBridge) CaptureDraft(ctx context.Context, rootID, branch, relPath string) (pythondocuments.EditorDraft, bool, error) {
	if b == nil || b.docs == nil {
		return pythondocuments.EditorDraft{}, false, nil
	}
	doc, ok, err := b.docs.OpenDocument(ctx, b.projectID, sourcebranch.ID(branch), rootID, relPath)
	if err != nil {
		// Propagate capture errors so HostDocumentStore never falls back to stale disk bytes.
		return pythondocuments.EditorDraft{}, false, err
	}
	if !ok {
		return pythondocuments.EditorDraft{}, false, nil
	}
	draft, err := b.draft(ctx, doc.ID)
	return draft, err == nil, err
}

// bridge keeps a missing editor a nil interface.
func (b *editorDocumentsBridge) bridge() pythondocuments.EditorBridge {
	if b == nil {
		return nil
	}
	return b
}

// UnreadVersion implements pythondocuments.EditorBridge. A document that is new
// since the start has no revision there, so all text typed in it counts.
func (b *editorDocumentsBridge) UnreadVersion(ctx context.Context, documentID string, current int64) (int64, error) {
	if b.startErr != nil {
		return 0, b.startErr
	}
	first, written, err := b.docs.FirstTextSince(ctx, b.projectID, documentID, b.started[documentID], b.callID)
	if err != nil || !written || first > current {
		return current, err
	}
	return first - 1, nil
}

// edit leaves data as the document's file, and changes the document only as the
// program saw it.
func (b *editorDocumentsBridge) edit(relPath string, base pythondocuments.DocumentVersion, data []byte) (tools.EditorDocumentEdit, error) {
	content, encoding, err := native.DecodeFinishedFile(relPath, data)
	if err != nil {
		return tools.EditorDocumentEdit{}, err
	}
	return tools.EditorDocumentEdit{
		DocumentID:       base.ID(),
		ExpectedRevision: base.Revision(),
		Content:          content,
		Encoding:         encoding,
		OperationID:      uuid.NewString(),
		SessionID:        b.sessionID,
		Turn:             b.turn,
		ToolCallID:       b.callID,
		ToolName:         "python",
		Pin: &tools.EditorDocumentPin{
			Revision:   base.Revision(),
			BaseSHA256: base.DiskSHA256(),
			Absent:     base.Absent(),
		},
	}, nil
}

func (b *editorDocumentsBridge) target(rootID, branch, relPath string) (native.DocumentEditTarget, error) {
	dir, ok := b.dirs[editorRootKey{id: rootID, branch: branch}]
	if !ok {
		return native.DocumentEditTarget{}, pythonruntime.ErrnoENOENT
	}
	return native.DocumentEditTarget{RootID: rootID, Path: relPath, Abs: filepath.Join(dir, filepath.FromSlash(relPath))}, nil
}

// preview describes an edit for the review of the whole program.
func (b *editorDocumentsBridge) preview(ctx context.Context, at pythonruntime.CanonicalTarget, base pythondocuments.DocumentVersion, data []byte) (tools.FileChange, error) {
	if b == nil {
		return tools.FileChange{}, pythondocuments.ErrMutationDoorUnavailable
	}
	target, err := b.target(at.RootID, at.Branch, at.RelPath)
	if err != nil {
		return tools.FileChange{}, err
	}
	edit, err := b.edit(at.RelPath, base, data)
	if err != nil {
		return tools.FileChange{}, err
	}
	open, ok, err := b.docs.OpenDocument(ctx, b.projectID, sourcebranch.ID(at.Branch), at.RootID, at.RelPath)
	if err != nil {
		return tools.FileChange{}, err
	}
	if ok && !open.Absent {
		checked, err := b.check(ctx, target.Abs, &open)
		if err != nil {
			return tools.FileChange{}, err
		}
		b.taken.Hold(target.Abs, checked)
	}
	return native.PreviewDocumentEdit(ctx, b.tc, b.docs, target, edit)
}

// check checks the text of a document that a change takes away.
func (b *editorDocumentsBridge) check(ctx context.Context, path string, open *tools.EditorDocumentText) (sourceview.Checked, error) {
	if open.Absent {
		return sourceview.CheckReplaced(ctx, b.tc, path)
	}
	return sourceview.CheckReplaced(ctx, b.tc, path, sourceview.Replaced{Abs: path, SHA256: open.SHA256, Document: open})
}

func (b *editorDocumentsBridge) PublishDraft(
	ctx context.Context,
	opID, rootID, branch, relPath string,
	base pythondocuments.DocumentVersion,
	data []byte,
	begin func(),
) (pythondocuments.DocumentRevision, bool, error) {
	if b == nil || b.docs == nil {
		return pythondocuments.DocumentRevision{}, false, nil
	}
	doc, ok, err := b.docs.OpenDocument(ctx, b.projectID, sourcebranch.ID(branch), rootID, relPath)
	if err != nil {
		return pythondocuments.DocumentRevision{}, false, err
	}
	if !ok {
		return pythondocuments.DocumentRevision{}, false, nil
	}
	if doc.ID != base.ID() {
		return pythondocuments.DocumentRevision{}, false, nil
	}

	edit, err := b.edit(relPath, base, data)
	if err != nil {
		return pythondocuments.DocumentRevision{}, true, err
	}
	if id := strings.TrimSpace(opID); id != "" {
		edit.OperationID = id
	}
	target, err := b.target(rootID, branch, relPath)
	if err != nil {
		return pythondocuments.DocumentRevision{}, false, err
	}
	checked, held := b.taken.At(target.Abs)
	if !held {
		if checked, err = b.check(ctx, target.Abs, &doc); err != nil {
			return pythondocuments.DocumentRevision{}, true, err
		}
		b.taken.Hold(target.Abs, checked)
	}
	res, err := native.PublishReviewedDocumentEdit(ctx, native.ReviewedPythonContext(b.tc, false), checked, b.docs, target, edit, func() error {
		begin()
		return nil
	})
	var unpublished *native.UnpublishedWrite
	if err != nil && !errors.As(err, &unpublished) {
		var fileChanged *tools.EditorFileChanged
		if errors.Is(err, tools.ErrEditorDocumentMoved) || errors.Is(err, tools.ErrEditorExecutionConflict) || errors.As(err, &fileChanged) {
			actual, draftErr := b.draft(ctx, doc.ID)
			if draftErr != nil {
				return pythondocuments.DocumentRevision{}, true, errors.Join(err, draftErr)
			}
			return pythondocuments.DocumentRevision{}, true, &pythondocuments.RevisionConflictError{
				Conflict: pythonruntime.RevisionConflict{
					Target: pythonruntime.CanonicalTarget{
						Namespace:  pythonruntime.NamespaceWorkspace,
						RootID:     rootID,
						Branch:     branch,
						DocumentID: doc.ID,
						RelPath:    relPath,
					},
					ExpectedRevision: pythondocuments.DocumentRevision{
						RootID:     rootID,
						Branch:     branch,
						DocumentID: base.ID(),
						Version:    base.Revision(),
						DiskSHA256: base.DiskSHA256(),
						Absent:     base.Absent(),
					}.Identity(),
					ActualRevision: actual.PinnedRevision(rootID, branch).Identity(),
				},
			}
		}
		return pythondocuments.DocumentRevision{}, true, err
	}
	committedRev := res.CommittedRevision
	if res.Replayed {
		if committedRev == 0 {
			return pythondocuments.DocumentRevision{}, true, &pythondocuments.OperationOutcomeUnresolvedError{OperationID: edit.OperationID}
		}
	} else {
		if committedRev == 0 {
			committedRev = res.Document.Revision
		}
		var before *string
		if !doc.Absent || doc.Text != "" {
			before = &doc.Text
		}
		native.RecordFileEdit(b.tc, rootID, relPath, before, res.Document.Text, false)
		b.taken.Report(ctx, b.tc, target.Abs)
		b.tc.WroteText(ctx, target.Abs, syntaxhealth.BeforeText(before), res.Document.Text)
	}

	diskSHA := ""
	if res.Saved {
		diskSHA = res.CommittedSHA256
	}
	revision := pythondocuments.DocumentRevision{
		RootID:       rootID,
		Branch:       branch,
		DocumentID:   res.Document.ID,
		Version:      committedRev,
		DiskSHA256:   diskSHA,
		UnsavedDraft: !res.Saved,
	}
	if unpublished != nil {
		return revision, true, &pythondocuments.UnsavedEditError{ChangedOutside: unpublished.FileChangedOutside(), Err: unpublished}
	}
	return revision, true, nil
}
