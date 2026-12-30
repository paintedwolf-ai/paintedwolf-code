package toolhost

import (
	"context"
	"errors"
	"strconv"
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
}

var _ pythondocuments.EditorBridge = (*editorDocumentsBridge)(nil)

func newEditorDocumentsBridge(tc tools.ToolContext) pythondocuments.EditorBridge {
	docs, ok := tools.ProjectDocuments(tc)
	if !ok || docs == nil {
		return nil
	}
	return &editorDocumentsBridge{
		tc:        tc,
		docs:      docs,
		projectID: tc.Identity.ProjectID,
		sessionID: tc.Identity.SessionID,
		turn:      tc.Identity.UserTurn,
		callID:    tc.Identity.ToolCallID,
	}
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
	file, err := b.docs.DraftFile(ctx, b.projectID, doc.ID, 0)
	if err != nil {
		return pythondocuments.EditorDraft{}, false, err
	}
	doc = file.Document
	return pythondocuments.EditorDraft{
		DocumentID: doc.ID,
		Revision:   strconv.FormatInt(doc.Revision, 10),
		Bytes:      file.Bytes,
		BaseSHA256: doc.BaseSHA256,
		Unsaved:    !doc.IsItsFile,
		Absent:     doc.Absent,
	}, true, nil
}

func (b *editorDocumentsBridge) PublishDraft(
	ctx context.Context,
	rootID, branch, relPath string,
	baseRev pythondocuments.DocumentRevision,
	data []byte,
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

	conflict := func() error {
		return &pythondocuments.RevisionConflictError{
			Conflict: pythonruntime.RevisionConflict{
				Target: pythonruntime.CanonicalTarget{
					Namespace:  pythonruntime.NamespaceWorkspace,
					RootID:     rootID,
					Branch:     branch,
					DocumentID: doc.ID,
					RelPath:    relPath,
				},
				ExpectedRevision: baseRev.Identity(),
				ActualRevision:   strconv.FormatInt(doc.Revision, 10),
			},
		}
	}

	content, encoding, err := native.DecodeFinishedFile(relPath, data)
	if err != nil {
		return pythondocuments.DocumentRevision{}, true, err
	}

	if baseRev.Absent != doc.Absent {
		return pythondocuments.DocumentRevision{}, true, conflict()
	}
	if baseRev.DocumentID != "" && doc.ID != "" && baseRev.DocumentID != doc.ID {
		return pythondocuments.DocumentRevision{}, true, conflict()
	}
	raw := strings.TrimSpace(baseRev.DocumentRevision)
	expectedRev, parseErr := strconv.ParseInt(raw, 10, 64)
	if raw == "" || parseErr != nil || expectedRev <= 0 {
		return pythondocuments.DocumentRevision{}, true, conflict()
	}

	edit := tools.EditorDocumentEdit{
		DocumentID:       doc.ID,
		ExpectedRevision: expectedRev,
		Content:          content,
		Encoding:         encoding,
		OperationID:      uuid.NewString(),
		SessionID:        b.sessionID,
		Turn:             b.turn,
		ToolCallID:       b.callID,
		ToolName:         "python",
		Pin: &tools.EditorDocumentPin{
			Revision:   expectedRev,
			BaseSHA256: baseRev.DiskSHA256,
			Absent:     baseRev.Absent,
		},
	}
	res, err := b.docs.ApplyAgentEdit(ctx, b.projectID, edit)
	if err != nil {
		var fileChanged *tools.EditorFileChanged
		if errors.Is(err, tools.ErrEditorDocumentMoved) || errors.Is(err, tools.ErrEditorExecutionConflict) || errors.As(err, &fileChanged) {
			return pythondocuments.DocumentRevision{}, true, conflict()
		}
		return pythondocuments.DocumentRevision{}, true, err
	}
	if res.PublicationError != nil {
		return pythondocuments.DocumentRevision{}, true, res.PublicationError
	}

	var before *string
	if !doc.Absent || doc.Text != "" {
		before = &doc.Text
	}
	native.RecordFileEdit(b.tc, rootID, relPath, before, res.Document.Text, false)

	return pythondocuments.DocumentRevision{
		RootID:           rootID,
		Branch:           branch,
		DocumentID:       res.Document.ID,
		DocumentRevision: strconv.FormatInt(res.Document.Revision, 10),
		DiskSHA256:       pythondocuments.SHA256Hex(data),
		UnsavedDraft:     !res.Saved,
	}, true, nil
}
