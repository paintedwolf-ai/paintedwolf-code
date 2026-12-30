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
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/textfile"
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

// NewEditorDocumentsBridge adapts the invocation's live editor documents onto pythondocuments.EditorBridge.
func NewEditorDocumentsBridge(tc tools.ToolContext) pythondocuments.EditorBridge {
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

	if err := validateBaseRevision(rootID, branch, relPath, doc, baseRev); err != nil {
		return pythondocuments.DocumentRevision{}, true, err
	}
	edit, err := b.prepareByteEdit(doc, baseRev, data)
	if err != nil {
		return pythondocuments.DocumentRevision{}, true, err
	}
	res, beforeDoc, err := b.applyReviewed(ctx, rootID, relPath, edit, pythondocuments.SHA256Hex(data))
	if err != nil {
		return pythondocuments.DocumentRevision{}, true, editorRefusalAsConflict(rootID, branch, relPath, doc.ID, baseRev, err)
	}
	if _, ok := native.DecodeEditableText(data); ok {
		var before *string
		if !beforeDoc.Absent || beforeDoc.Text != "" {
			beforeText := beforeDoc.Text
			before = &beforeText
		}
		native.RecordFileEdit(b.tc, rootID, relPath, before, res.Document.Text, false)
	}

	rev := pythondocuments.RevisionFromEditorDraft(rootID, branch, editorDraftFromDocument(res.Document))
	if res.PublicationError != nil {
		return rev, true, res.PublicationError
	}
	return rev, true, nil
}

func validateBaseRevision(rootID, branch, relPath string, doc tools.EditorDocumentText, baseRev pythondocuments.DocumentRevision) error {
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
	if baseRev.Absent != doc.Absent {
		return conflict()
	}
	if baseRev.DocumentID != "" && doc.ID != "" && baseRev.DocumentID != doc.ID {
		return conflict()
	}
	raw := strings.TrimSpace(baseRev.DocumentRevision)
	expectedRev, parseErr := strconv.ParseInt(raw, 10, 64)
	if raw == "" || parseErr != nil || expectedRev <= 0 {
		return conflict()
	}
	return nil
}

// ReviewOpenMove asks once for both halves of a move onto an open editor
// document (writing the destination and removing the source) before either
// half commits.
func (b *editorDocumentsBridge) ReviewOpenMove(
	ctx context.Context,
	srcRootID, srcRel string,
	dstRootID, dstBranch, dstRel string,
	dstBaseRev pythondocuments.DocumentRevision,
	payload []byte,
) (context.Context, error) {
	if b == nil || b.docs == nil {
		return ctx, nil
	}
	doc, ok, err := b.docs.OpenDocument(ctx, b.projectID, sourcebranch.ID(dstBranch), dstRootID, dstRel)
	if err != nil || !ok {
		return ctx, err
	}
	if err := validateBaseRevision(dstRootID, dstBranch, dstRel, doc, dstBaseRev); err != nil {
		return ctx, err
	}
	edit, err := b.prepareByteEdit(doc, dstBaseRev, payload)
	if err != nil {
		return ctx, err
	}
	dstAt := slices.IndexFunc(b.tc.Source.Roots, func(r projectroot.RootRef) bool { return r.ID == dstRootID })
	srcAt := slices.IndexFunc(b.tc.Source.Roots, func(r projectroot.RootRef) bool { return r.ID == srcRootID })
	if dstAt < 0 || srcAt < 0 {
		return ctx, fmt.Errorf("move root not attached")
	}
	dstRoot, srcRoot := b.tc.Source.Roots[dstAt], b.tc.Source.Roots[srcAt]
	dstResolved := projectpaths.Resolved{Abs: filepath.Join(dstRoot.Path, filepath.FromSlash(dstRel)), DisplayPath: dstRel, ScopeRel: dstRel, Root: dstRoot}
	previews, err := b.docs.PreviewAgentEdits(ctx, b.projectID, []tools.EditorDocumentEdit{edit})
	if err != nil {
		return ctx, editorRefusalAsConflict(dstRootID, dstBranch, dstRel, doc.ID, dstBaseRev, err)
	}
	if err := verifyPreviewMatchesBytes(previews[0], pythondocuments.SHA256Hex(payload)); err != nil {
		return ctx, err
	}
	dstChange := native.EditorFileChange(b.tc, dstResolved, previews[0])
	srcChange, err := native.PrepareRemovalFileChange(ctx, b.tc, srcRoot.Path, srcRel)
	if err != nil {
		return ctx, err
	}
	steps := []tools.FileChange{dstChange, srcChange}
	if b.tc.Files.FileChangeAsks != nil {
		return native.ReviewCoupledBatch(ctx, b.tc, steps, func(tc tools.ToolContext, ch tools.FileChange) error {
			return tc.ReviewFileChanges(ctx, ch)
		})
	}
	if err := b.tc.ReviewFileChanges(ctx, steps...); err != nil {
		return ctx, err
	}
	return tools.WithApprovedFileChanges(ctx, steps...), nil
}

func (b *editorDocumentsBridge) prepareByteEdit(doc tools.EditorDocumentText, baseRev pythondocuments.DocumentRevision, data []byte) (tools.EditorDocumentEdit, error) {
	limits := textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes)
	decoded, det, err := textfile.Decode(data, limits)
	if err != nil {
		return tools.EditorDocumentEdit{}, fmt.Errorf("open document cannot represent exact bytes: %w", err)
	}
	if textfile.HasMixedEOL(decoded) {
		return tools.EditorDocumentEdit{}, fmt.Errorf("open document cannot represent mixed line endings exactly")
	}
	eol := "lf"
	if strings.Contains(decoded, "\r\n") {
		eol = "crlf"
	}
	normalized := strings.ReplaceAll(decoded, "\r\n", "\n")
	roundTrip, err := textfile.EncodeBounded(textfile.SerializeEOL(normalized, eol), det.Encoding, limits)
	if err != nil || pythondocuments.SHA256Hex(roundTrip) != pythondocuments.SHA256Hex(data) {
		return tools.EditorDocumentEdit{}, fmt.Errorf("open document cannot represent exact bytes without altering encoding or line endings")
	}
	expectedRev := doc.Revision
	if raw := strings.TrimSpace(baseRev.DocumentRevision); raw != "" {
		if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
			expectedRev = parsed
		}
	}
	return tools.EditorDocumentEdit{
		DocumentID:       doc.ID,
		ExpectedRevision: expectedRev,
		Content:          normalized,
		Encoding:         det.Encoding,
		EOL:              eol,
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
	}, nil
}

func verifyPreviewMatchesBytes(preview tools.EditorDocumentPreview, wantSHA string) error {
	if wantSHA != "" && preview.AfterSHA256 != "" && preview.AfterSHA256 != wantSHA {
		return fmt.Errorf("open document preview bytes (%s) differ from source bytes (%s)", preview.AfterSHA256, wantSHA)
	}
	return nil
}

// applyReviewed puts an edit through the review every other write to an open
// document passes, then applies exactly the revision that was reviewed.
func (b *editorDocumentsBridge) applyReviewed(ctx context.Context, rootID, relPath string, edit tools.EditorDocumentEdit, wantSHA string) (tools.EditorDocumentApplied, tools.EditorDocumentText, error) {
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
	if previews[0].Before.Revision == edit.ExpectedRevision {
		if err := verifyPreviewMatchesBytes(previews[0], wantSHA); err != nil {
			return tools.EditorDocumentApplied{}, tools.EditorDocumentText{}, err
		}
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

func editorRefusalAsConflict(rootID, branch, relPath, docID string, baseRev pythondocuments.DocumentRevision, err error) error {
	if err == nil {
		return nil
	}
	var fileChanged *tools.EditorFileChanged
	if errors.Is(err, tools.ErrEditorDocumentMoved) || errors.Is(err, tools.ErrEditorExecutionConflict) || errors.As(err, &fileChanged) {
		return &pythondocuments.RevisionConflictError{
			Conflict: pythonruntime.RevisionConflict{
				Target: pythonruntime.CanonicalTarget{
					Namespace:  pythonruntime.NamespaceWorkspace,
					RootID:     rootID,
					Branch:     branch,
					DocumentID: docID,
					RelPath:    relPath,
				},
				ExpectedRevision: baseRev.Identity(),
				ActualRevision:   conflictActualRevision(docID, err),
			},
		}
	}
	return err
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
		}
		if rev.DocumentID == "" {
			rev.DocumentID = fallbackDocID
		}
		if moved.Current > 0 {
			rev.DocumentRevision = strconv.FormatInt(moved.Current, 10)
		}
		if id := rev.Identity(); id != "" {
			return id
		}
		return "unknown"
	}
	return "unknown"
}
