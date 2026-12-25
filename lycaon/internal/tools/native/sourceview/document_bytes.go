package sourceview

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// OpenDocument returns the accepted shared document for a project-tree path.
// A failed lookup is an error, never a silent fall back to disk.
func OpenDocument(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (tools.EditorDocumentText, bool, error) {
	defer tools.ReadingDrafts(ctx)()
	return openDocument(ctx, tctx, resolved)
}

// openPinnedFile captures and pins a revision under the program's read lock.
// Unsaved text comes with the file its save writes.
func openPinnedFile(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (tools.EditorDraftFile, bool, error) {
	defer tools.ReadingDrafts(ctx)()
	file, open, err := openFile(ctx, tctx, resolved)
	if err == nil && open {
		tools.PinDraft(ctx, file.Document.ID, file.Document.Revision)
	}
	return file, open, err
}

// OpenPinnedDraft captures and pins an unsaved revision with the file its save
// writes, under the program's read lock. A document without one is not open.
func OpenPinnedDraft(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (tools.EditorDraftFile, bool, error) {
	defer tools.ReadingDrafts(ctx)()
	file, open, err := openFile(ctx, tctx, resolved)
	if err != nil || !open || file.Document.IsItsFile {
		return tools.EditorDraftFile{}, false, err
	}
	tools.PinDraft(ctx, file.Document.ID, file.Document.Revision)
	return file, true, nil
}

// openFile takes unsaved text and its file from one answer, so typing or a
// save in between cannot separate them.
func openFile(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (tools.EditorDraftFile, bool, error) {
	doc, open, err := openDocument(ctx, tctx, resolved)
	if err != nil || !open || doc.IsItsFile {
		return tools.EditorDraftFile{Document: doc}, open, err
	}
	documents, _, ok := DocumentsFor(tctx, resolved)
	if !ok {
		return tools.EditorDraftFile{}, false, nil
	}
	file, err := documents.DraftFile(ctx, tctx.Identity.ProjectID, doc.ID, 0)
	return file, err == nil, err
}

func openDocument(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (tools.EditorDocumentText, bool, error) {
	documents, address, ok := DocumentsFor(tctx, resolved)
	if !ok {
		return tools.EditorDocumentText{}, false, nil
	}
	branch, err := tctx.SourceBranch(address.RootID)
	if err != nil {
		return tools.EditorDocumentText{}, false, err
	}
	doc, open, err := documents.OpenDocument(ctx, tctx.Identity.ProjectID, branch, address.RootID, address.Path)
	if errors.Is(err, projectsource.ErrSourceIsDirectory) {
		return tools.EditorDocumentText{}, false, DirectoryReject(resolved.DisplayPath)
	}
	if err != nil {
		return tools.EditorDocumentText{}, false, fmt.Errorf("read collaborative document: %w", err)
	}
	return doc, open, nil
}
