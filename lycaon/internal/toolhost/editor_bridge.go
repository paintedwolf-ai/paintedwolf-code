package toolhost

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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

func NewEditorDocumentsBridge(tc tools.ToolContext) pythondocuments.EditorBridge {
	return newEditorDocumentsBridge(tc)
}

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

func editorDraftFromDocument(doc tools.EditorDocumentText) pythondocuments.EditorDraft {
	return pythondocuments.EditorDraft{
		DocumentID: doc.ID,
		Revision:   strconv.FormatInt(doc.Revision, 10),
		Bytes:      []byte(doc.Text),
		BaseSHA256: doc.BaseSHA256,
		Dirty:      doc.Dirty,
		Absent:     doc.Absent,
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
	return editorDraftFromDocument(doc), true, nil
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
	if raw := strings.TrimSpace(baseRev.DocumentRevision); raw != "" {
		if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
			expectedRev = parsed
		}
	}

	edit := tools.EditorDocumentEdit{
		DocumentID:       doc.ID,
		ExpectedRevision: expectedRev,
		Content:          string(data),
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
	res, beforeDoc, err := b.applyReviewed(ctx, rootID, relPath, edit)
	if err != nil {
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
					ExpectedRevision: baseRev.Identity(),
					ActualRevision:   conflictActualRevision(doc.ID, err),
				},
			}
		}
		return pythondocuments.DocumentRevision{}, true, err
	}
	if res.PublicationError != nil {
		return pythondocuments.DocumentRevision{}, true, res.PublicationError
	}

	if _, ok := native.DecodeEditableText(data); ok {
		var before *string
		if !beforeDoc.Absent || beforeDoc.Text != "" {
			beforeText := beforeDoc.Text
			before = &beforeText
		}
		native.RecordFileEdit(b.tc, rootID, relPath, before, res.Document.Text, false)
	}

	return pythondocuments.RevisionFromEditorDraft(rootID, branch, editorDraftFromDocument(res.Document)), true, nil
}

// applyReviewed puts an edit through the review every other write to an open
// document passes, then applies exactly the revision that was reviewed.
func (b *editorDocumentsBridge) applyReviewed(ctx context.Context, rootID, relPath string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, tools.EditorDocumentText, error) {
	at := slices.IndexFunc(b.tc.Source.Roots, func(root projectroot.RootRef) bool { return root.ID == rootID })
	if at < 0 {
		return tools.EditorDocumentApplied{}, tools.EditorDocumentText{}, fmt.Errorf("open document root %s is not attached", rootID)
	}
	root := b.tc.Source.Roots[at]
	resolved := projectpaths.Resolved{Abs: filepath.Join(root.Path, filepath.FromSlash(relPath)), DisplayPath: relPath, ScopeRel: relPath, Root: root}
	previews, err := b.docs.PreviewAgentEdits(ctx, b.projectID, []tools.EditorDocumentEdit{edit})
	if err != nil {
		return tools.EditorDocumentApplied{}, tools.EditorDocumentText{}, err
	}
	if check := b.tc.Effects.CheckMutationProgress; check != nil {
		if err := check(ctx, root.ID, resolved.Abs); err != nil {
			return tools.EditorDocumentApplied{}, tools.EditorDocumentText{}, err
		}
	}
	if err := b.tc.ReviewFileChanges(ctx, native.EditorFileChange(b.tc, resolved, previews[0])); err != nil {
		return tools.EditorDocumentApplied{}, tools.EditorDocumentText{}, err
	}
	edit.ReviewedRevision = previews[0].Before.Revision
	applied, err := b.docs.ApplyAgentEdit(ctx, b.projectID, edit)
	return applied, previews[0].Before, err
}

func conflictActualRevision(fallbackDocID string, err error) string {
	var fileChanged *tools.EditorFileChanged
	if errors.As(err, &fileChanged) {
		rev := pythondocuments.DocumentRevision{
			RootID:     fileChanged.RootID,
			DocumentID: fileChanged.DocumentID,
			DiskSHA256: fileChanged.DiskSHA256,
			Absent:     fileChanged.DiskAbsent,
		}
		if rev.DocumentID == "" {
			rev.DocumentID = fallbackDocID
		}
		if fileChanged.CurrentRevision > 0 {
			rev.DocumentRevision = strconv.FormatInt(fileChanged.CurrentRevision, 10)
		}
		if rev.Absent {
			rev.DiskSHA256 = ""
		}
		if id := rev.Identity(); id != "" {
			return id
		}
		return "unknown"
	}
	var moved *tools.EditorDocumentMoved
	if errors.As(err, &moved) {
		rev := pythondocuments.DocumentRevision{
			DocumentID: moved.DocumentID,
			DiskSHA256: moved.DiskSHA256,
			Absent:     moved.Absent,
		}
		if rev.DocumentID == "" {
			rev.DocumentID = fallbackDocID
		}
		if moved.Current > 0 {
			rev.DocumentRevision = strconv.FormatInt(moved.Current, 10)
		}
		if rev.Absent {
			rev.DiskSHA256 = ""
		}
		if id := rev.Identity(); id != "" {
			return id
		}
		return "unknown"
	}
	return "unknown"
}
