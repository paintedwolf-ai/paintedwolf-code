package sourceview

import (
	"context"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// HoldsUnsavedText reuses the program’s inventory when available.
func HoldsUnsavedText(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (bool, error) {
	documents, address, ok := DocumentsFor(tctx, resolved)
	if !ok {
		return false, nil
	}
	branch, err := tctx.SourceBranch(address.RootID)
	if err != nil {
		return false, err
	}
	visit := func(path string, descendants bool, seen func(tools.EditorDocumentState)) error {
		return documents.VisitUnsavedDocuments(ctx, tctx.Identity.ProjectID, branch, address.RootID, path, descendants, func(state tools.EditorDocumentState) error {
			seen(state)
			return nil
		})
	}
	memo, ok := tools.ProgramDraftsFrom(ctx)
	if !ok {
		found := false
		err := visit(address.Path, false, func(tools.EditorDocumentState) { found = true })
		return found, err
	}
	return memo.Holds(address.RootID, address.Path, func() (map[string]bool, error) {
		paths := map[string]bool{}
		err := visit("", true, func(state tools.EditorDocumentState) { paths[state.Path] = true })
		return paths, err
	})
}

// UnsavedDocument returns the open document at abs while its text is not saved.
func UnsavedDocument(ctx context.Context, tctx tools.ToolContext, abs string) (*tools.EditorDocumentText, error) {
	root, rel, ok := tctx.RecordedLocation(abs)
	if !ok {
		return nil, nil
	}
	resolved := projectpaths.Resolved{Abs: abs, DisplayPath: tctx.WrittenPath(abs), ScopeRel: rel, Root: root, External: root.Outside}
	if unsaved, err := HoldsUnsavedText(ctx, tctx, resolved); err != nil || !unsaved {
		return nil, err
	}
	document, open, err := OpenDocument(ctx, tctx, resolved)
	if err != nil || !open || document.IsItsFile {
		return nil, err
	}
	return &document, nil
}
