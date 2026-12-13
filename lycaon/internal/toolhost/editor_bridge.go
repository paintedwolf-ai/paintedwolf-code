package toolhost

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/projectroot"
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
	tc          tools.ToolContext
	docs        tools.EditorDocuments
	projectID   string
	sessionID   string
	turn        int
	callID      string
	operation   string
	beforeApply func() // optional test hook between syntax validation and ApplyAgentEdit
}

var _ pythondocuments.EditorBridge = (*editorDocumentsBridge)(nil)

func newEditorDocumentsBridge(tc tools.ToolContext) pythondocuments.EditorBridge {
	return newEditorDocumentsBridgeForOperation(tc, "python")
}

func newEditorDocumentsBridgeForOperation(tc tools.ToolContext, operation string) pythondocuments.EditorBridge {
	docs, ok := tools.ProjectDocuments(tc)
	if !ok || docs == nil {
		return nil
	}
	op := strings.TrimSpace(operation)
	if op == "" {
		op = "python"
	}
	return &editorDocumentsBridge{
		tc:        tc,
		docs:      docs,
		projectID: tc.Identity.ProjectID,
		sessionID: tc.Identity.SessionID,
		turn:      tc.Identity.UserTurn,
		callID:    tc.Identity.ToolCallID,
		operation: op,
	}
}

func (b *editorDocumentsBridge) operationName() string {
	if b != nil && strings.TrimSpace(b.operation) != "" {
		return strings.TrimSpace(b.operation)
	}
	return "python"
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
	return pythondocuments.EditorDraft{
		DocumentID: doc.ID,
		Revision:   strconv.FormatInt(doc.Revision, 10),
		Bytes:      []byte(doc.Text),
		BaseSHA256: doc.BaseSHA256,
		Dirty:      doc.Dirty,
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

	expectedRev := doc.Revision
	hasNumericBase := false
	if raw := strings.TrimSpace(baseRev.DocumentRevision); raw != "" {
		if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
			expectedRev = parsed
			hasNumericBase = true
		}
	}

	if !editorBaseMatchesLiveDoc(baseRev, doc, expectedRev, hasNumericBase) {
		return pythondocuments.DocumentRevision{}, true, &pythondocuments.RevisionConflictError{
			Conflict: editorRevisionConflict(rootID, branch, relPath, baseRev, doc),
		}
	}

	if rootID != projectroot.VirtualScratchLabel {
		// An unsaved draft with prior text is existing prior content even when
		// the path is still absent on disk.
		beforeAbsent := (baseRev.Absent || doc.Absent) && !doc.Dirty && doc.Text == ""
		if err := native.ValidateSourcePublicationSyntax(ctx, b.operationName(), relPath, beforeAbsent, []byte(doc.Text), true, data); err != nil {
			return pythondocuments.DocumentRevision{}, true, err
		}
	}
	if b.beforeApply != nil {
		b.beforeApply()
	}

	edit := tools.EditorDocumentEdit{
		DocumentID:       doc.ID,
		ExpectedRevision: doc.Revision,
		ReviewedRevision: doc.Revision,
		Content:          string(data),
		OperationID:      uuid.NewString(),
		SessionID:        b.sessionID,
		Turn:             b.turn,
		ToolCallID:       b.callID,
		ToolName:         b.operationName(),
		Pin: &tools.EditorDocumentPin{
			Revision:   doc.Revision,
			BaseSHA256: baseRev.DiskSHA256,
			Absent:     baseRev.Absent,
		},
	}
	res, err := b.docs.ApplyAgentEdit(ctx, b.projectID, edit)
	if err != nil {
		var fileChanged *tools.EditorFileChanged
		if errors.Is(err, tools.ErrEditorDocumentMoved) || errors.Is(err, tools.ErrEditorExecutionConflict) || errors.As(err, &fileChanged) {
			return pythondocuments.DocumentRevision{}, true, &pythondocuments.RevisionConflictError{
				Conflict: editorRevisionConflict(rootID, branch, relPath, baseRev, doc),
			}
		}
		return pythondocuments.DocumentRevision{}, true, err
	}
	if res.PublicationError != nil {
		return pythondocuments.DocumentRevision{}, true, res.PublicationError
	}

	if _, ok := native.DecodeEditableText(data); ok {
		var before *string
		if !doc.Absent || doc.Text != "" {
			beforeText := doc.Text
			before = &beforeText
		}
		native.RecordFileEdit(b.tc, rootID, relPath, before, res.Document.Text, false)
	}

	return pythondocuments.DocumentRevision{
		RootID:           rootID,
		Branch:           branch,
		DocumentID:       res.Document.ID,
		DocumentRevision: strconv.FormatInt(res.Document.Revision, 10),
		DiskSHA256:       pythondocuments.SHA256Hex(data),
		UnsavedDraft:     !res.Saved,
	}, true, nil
}

func editorBaseMatchesLiveDoc(baseRev pythondocuments.DocumentRevision, doc tools.EditorDocumentText, expectedRev int64, hasNumericBase bool) bool {
	if baseRev.DocumentID != "" && baseRev.DocumentID != doc.ID {
		return false
	}
	if hasNumericBase {
		if expectedRev != doc.Revision {
			return false
		}
		if doc.Dirty != baseRev.UnsavedDraft {
			return false
		}
		if !baseRev.UnsavedDraft && baseRev.DiskSHA256 != "" && doc.BaseSHA256 != "" && doc.BaseSHA256 != baseRev.DiskSHA256 {
			return false
		}
		return true
	}
	if baseRev.Absent {
		return doc.Absent && !doc.Dirty && doc.Text == ""
	}
	if doc.Absent || doc.Dirty {
		return false
	}
	if baseRev.DiskSHA256 != "" {
		if doc.BaseSHA256 != "" {
			return doc.BaseSHA256 == baseRev.DiskSHA256
		}
		return pythondocuments.SHA256Hex([]byte(doc.Text)) == baseRev.DiskSHA256
	}
	return true
}

func editorRevisionConflict(rootID, branch, relPath string, baseRev pythondocuments.DocumentRevision, doc tools.EditorDocumentText) pythonruntime.RevisionConflict {
	actualRev := strconv.FormatInt(doc.Revision, 10)
	if doc.ID != "" {
		actualRev = "doc=" + doc.ID + "|rev=" + actualRev
	}
	return pythonruntime.RevisionConflict{
		Target: pythonruntime.CanonicalTarget{
			Namespace:  pythonruntime.NamespaceWorkspace,
			RootID:     rootID,
			Branch:     branch,
			DocumentID: doc.ID,
			RelPath:    relPath,
		},
		ExpectedRevision: baseRev.Identity(),
		ActualRevision:   actualRev,
	}
}
