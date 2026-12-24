package searchadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/textfile"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type replacedFile struct{ RootID, Path string }

// replacementRun applies one reviewed replacement: files with a document change
// through that document, the others in one batch write.
type replacementRun struct {
	handler     *Handler
	project     *project.Project
	operationID uuid.UUID
	input       wire.SearchReplaceApplyRequest
	files       []search.ReplaceApplyFile
	query       search.Node
	flags       search.MatchFlags
	sessionID   string
	turn        int
}

func (r replacementRun) apply(ctx context.Context) (wire.SearchReplaceApplyResponse, error) {
	result := wire.SearchReplaceApplyResponse{Files: make([]wire.SearchReplaceFileOutcome, 0, len(r.files)), BatchID: r.operationID.String()}
	written, err := r.writeClosedFiles(ctx)
	if err != nil {
		return result, err
	}
	for _, file := range r.files {
		outcome, ok := written[replacedFile{RootID: file.RootID, Path: file.Path}]
		if !ok {
			outcome, err = r.editDocument(ctx, file)
			if err != nil {
				return result, err
			}
		}
		result.Files = append(result.Files, outcome)
	}
	return result, nil
}

// writeClosedFiles journals which files had no document, so a repeated request
// divides the files as the first one did.
func (r replacementRun) writeClosedFiles(ctx context.Context) (map[replacedFile]wire.SearchReplaceFileOutcome, error) {
	response, err := r.handler.sourceMutations.BatchWrite(ctx, r.operationID.String(), r.project, projectsource.SourceBatchWriteRequest{
		Input: r.input, SessionID: r.sessionID, Turn: r.turn,
		Prepare: func() (projectsource.SourceBatchWritePlan, error) {
			var closed []search.ReplaceApplyFile
			for _, file := range r.files {
				document, err := r.document(ctx, file)
				if err != nil {
					return projectsource.SourceBatchWritePlan{}, err
				}
				if document == nil {
					closed = append(closed, file)
				}
			}
			plan, err := r.plan(replacementText{project: r.project}, closed)
			if err != nil {
				return projectsource.SourceBatchWritePlan{}, err
			}
			writes := make([]projectsource.SourceWriteRequest, 0, len(plan.Writes))
			for _, write := range plan.Writes {
				writes = append(writes, projectsource.SourceWriteRequest{
					RootID: write.RootID, Path: write.Path, Content: write.Content,
					Encoding: write.Encoding, BaseSHA256: write.BaseSHA256,
				})
			}
			outcomes := make([]wire.SearchReplaceFileOutcome, 0, len(plan.Files))
			for _, file := range plan.Files {
				outcomes = append(outcomes, replacementOutcome(file))
			}
			encoded, err := json.Marshal(outcomes)
			return projectsource.SourceBatchWritePlan{Writes: writes, Response: encoded}, err
		},
	})
	if err != nil {
		return nil, err
	}
	var outcomes []wire.SearchReplaceFileOutcome
	if err := json.Unmarshal(response, &outcomes); err != nil {
		return nil, err
	}
	written := make(map[replacedFile]wire.SearchReplaceFileOutcome, len(outcomes))
	for _, outcome := range outcomes {
		written[replacedFile{RootID: outcome.RootID, Path: outcome.Path}] = outcome
	}
	return written, nil
}

func (r replacementRun) editDocument(ctx context.Context, file search.ReplaceApplyFile) (wire.SearchReplaceFileOutcome, error) {
	outcome := wire.SearchReplaceFileOutcome{RootID: file.RootID, Path: file.Path}
	document, err := r.document(ctx, file)
	if err != nil {
		return outcome, err
	}
	if document == nil {
		outcome.Skipped, outcome.Reason = true, wire.SearchReplaceSkipWriteConflict
		return outcome, nil
	}
	if caller, ok := people.Caller(ctx); !ok || !people.MayInvoke(caller, "openEditorDocument") {
		outcome.Skipped, outcome.Reason = true, wire.SearchReplaceSkipPathDenied
		return outcome, nil
	}
	documents := r.handler.editorDocuments
	operationID := uuid.NewSHA1(r.operationID, []byte(document.ID)).String()
	accepted, err := documents.EditAccepted(ctx, document.ID, operationID)
	if err != nil {
		return outcome, err
	}
	if accepted {
		selected := map[int]bool{}
		for _, hunk := range file.HunkIndexes {
			selected[hunk] = true
		}
		outcome.Applied, outcome.Matches = true, len(selected)
		return outcome, nil
	}
	plan, err := r.plan(replacementText{project: r.project, document: document}, []search.ReplaceApplyFile{file})
	if err != nil {
		return outcome, err
	}
	outcome = replacementOutcome(plan.Files[0])
	if len(plan.Writes) == 0 {
		return outcome, nil
	}
	_, err = documents.ApplyPersonEdit(ctx, editordoc.DocumentEdit{
		ProjectID: r.project.ID, DocumentID: document.ID, ExpectedRevision: document.Revision, Content: plan.Writes[0].Content,
		OperationID: operationID, BatchID: r.operationID.String(), SessionID: r.sessionID, Turn: r.turn,
	})
	if err != nil {
		slog.InfoContext(ctx, "replacement left an open document", "document_id", document.ID, "err", err)
		outcome.Applied, outcome.Skipped, outcome.Matches = false, true, 0
		outcome.Reason = replacementEditReason(err)
	}
	return outcome, nil
}

func (r replacementRun) document(ctx context.Context, file search.ReplaceApplyFile) (*editordoc.Document, error) {
	return r.handler.editorDocuments.DocumentAt(ctx, r.project, file.RootID, file.Path)
}

func (r replacementRun) plan(text replacementText, files []search.ReplaceApplyFile) (search.ReplacePlanResult, error) {
	return search.PlanReplace(search.ReplacePlanRequest{
		Query: r.query, Replacement: r.input.Replacement, Flags: r.flags, Store: text, Files: files,
	})
}

func replacementOutcome(file search.ReplaceFileOutcome) wire.SearchReplaceFileOutcome {
	return wire.SearchReplaceFileOutcome{
		RootID: file.RootID, Path: file.Path, Applied: file.Applied, Skipped: file.Skipped,
		Reason: file.Reason, Matches: file.Matches,
	}
}

func replacementEditReason(err error) wire.SearchReplaceSkipReason {
	switch {
	case errors.Is(err, editordoc.ErrRevisionConflict), errors.Is(err, projectsource.ErrSourceWriteConflict):
		return wire.SearchReplaceSkipWriteConflict
	case errors.Is(err, projectsource.ErrSourceWriteTooLarge), errors.Is(err, textfile.ErrTextTooLarge), errors.Is(err, textfile.ErrRawTooLarge):
		return wire.SearchReplaceSkipTooLarge
	default:
		return wire.SearchReplaceSkipWriteFailed
	}
}

// replacementText reads what search and the preview read: a document's unsaved
// text, or the saved file.
type replacementText struct {
	project  *project.Project
	document *editordoc.Document
}

func (t replacementText) ReadReplaceContent(rootID, path string) (search.ReplaceContentRead, error) {
	if t.document != nil && t.document.Dirty {
		return search.ReplaceContentRead{Content: t.document.Draft, Encoding: t.document.Encoding,
			SHA256: textfile.SHA256([]byte(t.document.Draft))}, nil
	}
	read, err := projectsource.ReadProjectSource(t.project, projectsource.SourceReadRequest{Path: path, RootID: rootID})
	if err != nil {
		return search.ReplaceContentRead{}, replaceReadError(err)
	}
	if t.document != nil && t.document.BaseSHA256 != read.SHA256 {
		return search.ReplaceContentRead{}, search.ErrReplaceWriteConflict
	}
	return search.ReplaceContentRead{Content: read.Content, SHA256: read.SHA256, Encoding: read.Encoding,
		Truncated: read.OverLimit, Binary: read.Binary}, nil
}

func replaceReadError(err error) error {
	switch {
	case errors.Is(err, projectsource.ErrSourceWriteConflict):
		return search.ErrReplaceWriteConflict
	case errors.Is(err, projectsource.ErrSourceWriteTooLarge):
		return search.ErrReplaceTooLarge
	case errors.Is(err, projectsource.ErrSourceBinary):
		return search.ErrReplaceBinary
	case errors.Is(err, projectsource.ErrSourceNotFound):
		return search.ErrReplaceNotFound
	case errors.Is(err, projectsource.ErrSourcePathDenied):
		return search.ErrReplacePathDenied
	default:
		return err
	}
}
