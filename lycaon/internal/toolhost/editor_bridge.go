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
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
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
	var (
		draft pythondocuments.EditorDraft
		found bool
	)
	err := b.docs.VisitUnsavedDocuments(ctx, b.projectID, sourcebranch.ID(branch), rootID, relPath, false, func(state tools.EditorDocumentState) error {
		draft = pythondocuments.EditorDraft{
			DocumentID: state.ID,
			Revision:   state.Revision,
			Size:       state.DraftBytes,
			BaseSHA256: state.BaseSHA256,
			Dirty:      true,
			Absent:     state.Absent,
		}
		found = true
		return nil
	})
	if err != nil {
		return pythondocuments.EditorDraft{}, false, err
	}
	return draft, found, nil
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
	return editorDraft(doc), true, nil
}

func editorDraft(doc tools.EditorDocumentText) pythondocuments.EditorDraft {
	return pythondocuments.EditorDraft{
		DocumentID: doc.ID,
		Revision:   doc.Revision,
		Bytes:      []byte(doc.Text),
		BaseSHA256: doc.BaseSHA256,
		Dirty:      doc.Dirty,
		Absent:     doc.Absent,
	}
}

func editorDraftRevision(rootID, branch string, doc tools.EditorDocumentText) pythondocuments.DocumentRevision {
	diskSHA := doc.BaseSHA256
	if diskSHA == "" {
		diskSHA = pythondocuments.SHA256Hex([]byte(doc.Text))
	}
	return pythondocuments.DocumentRevision{
		RootID:       rootID,
		Branch:       branch,
		DocumentID:   doc.ID,
		Version:      doc.Revision,
		DiskSHA256:   diskSHA,
		UnsavedDraft: doc.Dirty,
		Absent:       doc.Absent,
	}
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

// edit changes the document only as the program saw it.
func (b *editorDocumentsBridge) edit(base pythondocuments.DocumentVersion, data []byte) tools.EditorDocumentEdit {
	return tools.EditorDocumentEdit{
		DocumentID:       base.ID(),
		ExpectedRevision: base.Revision(),
		Content:          string(data),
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
	}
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
	return native.PreviewDocumentEdit(ctx, b.tc, b.docs, target, b.edit(base, data))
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

	edit := b.edit(base, data)
	if id := strings.TrimSpace(opID); id != "" {
		edit.OperationID = id
	}
	target, err := b.target(rootID, branch, relPath)
	if err != nil {
		return pythondocuments.DocumentRevision{}, false, err
	}
	res, err := native.PublishReviewedDocumentEdit(ctx, native.ReviewedPythonContext(b.tc, false), b.docs, target, edit, func() error {
		begin()
		return nil
	})
	var unpublished *native.UnpublishedWrite
	if err != nil && !errors.As(err, &unpublished) {
		var fileChanged *tools.EditorFileChanged
		if errors.Is(err, tools.ErrEditorDocumentMoved) || errors.Is(err, tools.ErrEditorExecutionConflict) || errors.As(err, &fileChanged) {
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
					ActualRevision: editorDraftRevision(rootID, branch, doc).Identity(),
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
		if _, ok := native.DecodeEditableText(data); ok {
			var before *string
			if !doc.Absent || doc.Text != "" {
				beforeText := doc.Text
				before = &beforeText
			}
			native.RecordFileEdit(b.tc, rootID, relPath, before, res.Document.Text, false)
		}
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
