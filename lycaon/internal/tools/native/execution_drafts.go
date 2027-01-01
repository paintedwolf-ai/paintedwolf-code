package native

import (
	"context"
	"errors"
	"math"

	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// SaveDrafts saves drafts at the admitted destination before mutation.
func (e ExecutionRevisions) SaveDrafts(ctx context.Context, tctx tools.ToolContext, path string, descendants bool) error {
	resolved, err := projectpaths.ResolveWrite(ctx, e.Boundary, tctx, path)
	if err != nil {
		return err
	}
	return SaveResolvedDrafts(ctx, tctx, resolved, descendants)
}

// SaveResolvedDrafts saves drafts under an existing path binding.
func SaveResolvedDrafts(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, descendants bool) error {
	documents, address, ok := sourceview.DocumentsFor(tctx, resolved)
	if !ok {
		return nil
	}
	branch, err := tctx.SourceBranch(address.RootID)
	if err != nil {
		return err
	}
	queryPath := address.Path
	if queryPath == "." {
		queryPath = ""
	}
	err = documents.SaveForAgentOperation(ctx, tctx.Identity.ProjectID, branch, address.RootID, queryPath, descendants, tools.DraftSaveCall(ctx, tctx))
	var changed *tools.EditorFileChanged
	if errors.As(err, &changed) {
		resolved.ScopeRel, resolved.DisplayPath = changed.Path, address.DisplayPath(changed.Path)
		return fileChangedConflict(resolved, changed)
	}
	return err
}

// anyDraftSize is the limit for an unsaved draft that is moved or removed whole.
// The editor bounds its text, and the capture reserves the memory.
const anyDraftSize = math.MaxInt64

// captureDocument pins the encoded bytes an unsaved draft would publish.
func (e ExecutionRevisions) captureDocument(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, maxBytes int64) (data []byte, revision toolcontract.ExecutionRevision, release func(), ok bool, err error) {
	unsaved, err := sourceview.HoldsUnsavedText(ctx, tctx, resolved)
	if err != nil || !unsaved {
		return nil, revision, nil, false, err
	}
	file, open, err := sourceview.OpenPinnedDraft(ctx, tctx, resolved)
	if err != nil || !open {
		return nil, revision, nil, false, err
	}
	// Unsaved text is read without opening the file it belongs to.
	if err := tctx.ReviewFileReads(ctx, resolved.Abs); err != nil {
		return nil, revision, nil, false, err
	}
	doc, encoded := file.Document, file.Bytes
	root, rel := revisionLocation(resolved)
	revision = toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Mode: toolcontract.AcceptedDocumentRevision, Basis: toolcontract.CapturedRevision,
		RootID: root, Path: rel, DocumentID: doc.ID, DocumentRevision: doc.Revision, DiskSHA256: doc.BaseSHA256, Representation: toolcontract.OriginalEncodedBytes}
	if int64(len(encoded)) > maxBytes {
		return nil, revision, nil, false, sourceview.AccessRead.SizeReject("read", resolved.DisplayPath, int64(len(encoded)), maxBytes)
	}
	release, err = e.reserveCapture(ctx, int64(len(encoded)))
	if err != nil {
		return nil, revision, nil, false, err
	}
	revision.ContentSHA256, revision.ContentBytes = textfile.SHA256(encoded), int64(len(encoded))
	if err := revision.Validate(); err != nil {
		release()
		return nil, revision, nil, false, err
	}
	return encoded, revision, release, true, nil
}

func divergedConflict(resolved projectpaths.Resolved, revision toolcontract.ExecutionRevision, doc *tools.EditorDocumentText) *ExecutionRevisionConflict {
	changed := &tools.EditorFileChanged{RootID: resolved.Root.ID, Path: revision.Path, BaseSHA256: doc.BaseSHA256, BaseAbsent: doc.BaseSHA256 == "", DiskAbsent: true}
	if _, disk, err := captureRawRevision(resolved, revision); err == nil {
		changed.DiskSHA256, changed.DiskAbsent = disk.DiskSHA256, false
	}
	conflict := fileChangedConflict(resolved, changed)
	conflict.Path = resolved.DisplayPath
	return conflict
}

func fileChangedConflict(resolved projectpaths.Resolved, changed *tools.EditorFileChanged) *ExecutionRevisionConflict {
	root, _ := revisionLocation(resolved)
	revision := func(sha string, absent bool) toolcontract.ExecutionRevision {
		r := toolcontract.ExecutionRevision{Role: toolcontract.DestinationRevision, Mode: toolcontract.PublishedDiskRevision, Basis: toolcontract.CapturedRevision,
			RootID: root, Path: changed.Path, DiskSHA256: sha, Representation: toolcontract.OriginalEncodedBytes, ContentSHA256: sha}
		if absent {
			r.Mode, r.DiskSHA256, r.ContentSHA256 = toolcontract.AbsentRevision, "", ""
		}
		return r
	}
	return &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: revision(changed.BaseSHA256, changed.BaseAbsent), Current: revision(changed.DiskSHA256, changed.DiskAbsent)}
}
