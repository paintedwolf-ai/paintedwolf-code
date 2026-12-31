package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// WriteInput is shared by retained structured write and native command adapters.
type WriteInput struct {
	// Operation names the form the write serves, as review rules and rejections
	// know it; empty is a plain write.
	Operation string
	Path      string
	Content   string
	Append    bool
	Admission WriteAdmission
	// Destination and Sources are the execution-pinned admission's captures:
	// the destination revision or absence, and the inputs Content came from.
	Destination toolcontract.ExecutionRevision
	Sources     []toolcontract.ExecutionRevision
	// Memory is the invoking program's existing admission; conversational writes omit it.
	Memory *toolcontract.ProgramMemory
	// RecordBase records the actual conversational destination before publication.
	RecordBase func(toolcontract.ExecutionRevision) error
	// Exact publishes Bytes verbatim instead of encoding Content: a program's
	// redirect output, text or not. It requires the execution-pinned admission.
	Exact bool
	Bytes []byte
	// Source borrows an exact raw stream for this call; SourceBytes is its length.
	Source      io.Reader
	SourceBytes int64
	// Mode is the permission an exact pinned write gives a file it creates;
	// zero uses the ordinary write mode. A replaced file keeps its own.
	Mode os.FileMode
}

type WriteAdmission uint8

const (
	// WriteConversational edits from the chat's delivered read and rebases
	// compatible concurrent changes.
	WriteConversational WriteAdmission = iota
	// WriteExecutionPinned publishes a program's prepared bytes only at the
	// captured revisions; any movement conflicts without a retry.
	WriteExecutionPinned
)

// WriteResult distinguishes accepted document edits from saved publication.
type WriteResult struct {
	Path             string
	Appended         bool
	InputBytes       int
	ResultBytes      int
	Accepted         bool
	Saved            bool
	HeldVersionID    string
	PublicationError error
	Note             string
	// DocumentID and AcceptedRevision identify a pinned write's accepted
	// document revision; PublishedSHA256 hashes the file once it holds it.
	DocumentID       string
	AcceptedRevision int64
	PublishedSHA256  string
}

// Apply performs the complete native write operation, including scope, review,
// revision, syntax, attribution and the existing source write door. An error
// that came after the content was in place accompanies the result.
func (t *WriteTool) Apply(ctx context.Context, input WriteInput, tctx tools.ToolContext) (result WriteResult, err error) {
	if input.Source != nil && (!input.Exact || input.Admission != WriteExecutionPinned) {
		return WriteResult{}, unsupportedWriteAdmission()
	}
	if input.Admission != WriteConversational && input.Admission != WriteExecutionPinned {
		return WriteResult{}, unsupportedWriteAdmission()
	}
	if input.Exact && ((input.Source != nil && (input.Bytes != nil || input.SourceBytes < 0 || input.SourceBytes == math.MaxInt64)) || (input.Source == nil && input.SourceBytes != 0)) {
		return WriteResult{}, unsupportedWriteAdmission()
	}
	path := input.Path
	if path == "" {
		return WriteResult{}, toolkit.MissingArg("path")
	}
	if err := assertProfileWriteScope(ctx, t.Boundary, tctx, path, "write"); err != nil {
		return WriteResult{}, writeScopeReject(ctx, t.Boundary, tctx, path, tctx.ProfileID(), "write", err)
	}
	if err := beforeWorkerMutation(ctx, tctx, path); err != nil {
		return WriteResult{}, err
	}
	resolved, err := projectpaths.ResolveWrite(ctx, t.Boundary, tctx, path)
	if err != nil {
		return WriteResult{}, err
	}
	defer func() {
		if err == nil && result.Saved {
			tools.RecordOwnRevision(ctx, resolved.Abs, result.PublishedSHA256)
			tctx.Files.ProgramReads.Rewritten(resolved.Abs)
		}
	}()
	review, err := prepareContentReview(ctx, t.ContentApply, input.operation(), resolved, tctx)
	if err != nil {
		return WriteResult{}, err
	}
	if input.Admission == WriteExecutionPinned {
		defer func() {
			if err == nil && result.Accepted && !result.Saved {
				err = &UnpublishedWrite{Result: result}
			}
			var committed *CommittedWrite
			if errors.As(err, &committed) {
				if result.Path == "" {
					result.Path = resolved.DisplayPath
				}
				result.Accepted = true
				result.Saved = true
				if result.PublishedSHA256 == "" {
					result.PublishedSHA256 = committed.SHA256
				}
			}
		}()

		if input.Exact {
			return t.applyPinnedBytes(ctx, input, tctx, resolved, review)
		}
		return t.applyPinned(ctx, input, tctx, resolved, review)
	}
	if input.Exact {
		return WriteResult{}, unsupportedWriteAdmission()
	}
	if err := rejectReadOnlyDestination(resolved); err != nil {
		return WriteResult{}, err
	}
	return retryEditorOperation(ctx, resolved.DisplayPath, func() (WriteResult, error) {
		// A missing file is a create; otherwise the base is the served source text.
		op := input.operation()
		var before *string
		st, _, err := loadAgentSourceText(ctx, op, tctx, resolved)
		if err == nil {
			beforeText := st.Content
			before = &beforeText
		} else if !os.IsNotExist(err) {
			if toolrejection.AsToolReject(err) != nil {
				return WriteResult{}, err
			}
			return WriteResult{}, fmt.Errorf("read failed: %w", err)
		}
		if input.RecordBase != nil {
			revision := textDestinationRevision(resolved, st, before != nil)
			if err := input.RecordBase(revision); err != nil {
				return WriteResult{}, err
			}
		}
		return t.writeText(ctx, tctx, resolved, st, before, input, review, func(final string) (landing, error) {
			authored := input.Content
			if input.Append && before != nil {
				authored = *before + input.Content
			}
			return landEditedText(ctx, tctx, op, resolved, st, editorTextProposal{Authored: authored, Reviewed: final})
		})
	})
}

// StructuredEditInput configures a document-aware conversational edit whose
// transform computes against the chat's delivered read basis and rebases via
// editordoc.Service.ApplyAgentEdit.
type StructuredEditInput struct {
	Operation string
	Path      string
	Memory    *toolcontract.ProgramMemory
	// RecordSource records the loaded source revision before landing a changed edit.
	RecordSource func(toolcontract.ExecutionRevision) error
}

// ApplyStructuredEdit enforces the chat's conversational read basis before
// running transform, avoids premature person-draft autosave on refusal, rebases
// non-overlapping concurrent edits, and updates/withdraws the read basis via
// AdvanceAgentRead.
func (t *WriteTool) ApplyStructuredEdit(
	ctx context.Context,
	input StructuredEditInput,
	tctx tools.ToolContext,
	transform func(resolved projectpaths.Resolved, source string, editor *tools.EditorDocumentText) (string, bool, error),
) (WriteResult, error) {
	op := input.Operation
	if op == "" {
		op = "edit"
	}
	path := input.Path
	if path == "" {
		return WriteResult{}, toolkit.MissingArg("path")
	}
	if err := assertProfileWriteScope(ctx, t.Boundary, tctx, path, op); err != nil {
		return WriteResult{}, writeScopeReject(ctx, t.Boundary, tctx, path, tctx.ProfileID(), op, err)
	}
	if err := beforeWorkerMutation(ctx, tctx, path); err != nil {
		return WriteResult{}, err
	}
	resolved, err := projectpaths.ResolveWrite(ctx, t.Boundary, tctx, path)
	if err != nil {
		return WriteResult{}, err
	}
	review, err := prepareContentReview(ctx, t.ContentApply, op, resolved, tctx)
	if err != nil {
		return WriteResult{}, err
	}
	return retryEditorOperation(ctx, resolved.DisplayPath, func() (WriteResult, error) {
		st, revision, err := loadAgentSourceText(ctx, op, tctx, resolved)
		if err != nil {
			return WriteResult{}, err
		}
		edited, changed, err := transform(resolved, st.Content, st.Editor)
		if err != nil || !changed {
			return WriteResult{Path: resolved.DisplayPath}, err
		}
		if input.RecordSource != nil {
			if err := input.RecordSource(revision); err != nil {
				return WriteResult{}, err
			}
		}
		beforeText := st.Content
		writeIn := WriteInput{
			Operation: op,
			Path:      resolved.Abs,
			Content:   edited,
			Memory:    input.Memory,
			Admission: WriteConversational,
		}
		return t.writeText(ctx, tctx, resolved, st, &beforeText, writeIn, review, func(final string) (landing, error) {
			return landEditedText(ctx, tctx, op, resolved, st, editorTextProposal{Authored: edited, Reviewed: final})
		})
	})
}

// writeText runs the gates both admissions share, then lands the final text.
func (t *WriteTool) writeText(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, st sourceview.Text, before *string, input WriteInput, review ContentReview, land func(string) (landing, error)) (WriteResult, error) {
	path := resolved.DisplayPath
	proposed := input.Content
	if input.Append {
		if before == nil {
			return WriteResult{}, sourceview.PathNotFound("write", path, resolved.Abs)
		}
		proposed = *before + input.Content
	}
	if err := guardMutationContent(input.operation(), path, proposed); err != nil {
		return WriteResult{}, err
	}
	finalContent := proposed
	reportTextIntent(tctx, resolved, st, before != nil, proposed)
	if review != nil {
		var err error
		finalContent, err = review.ApproveText(ctx, before, proposed, tctx)
		if err != nil {
			return WriteResult{}, err
		}
		if finalContent != proposed {
			reportTextIntent(tctx, resolved, st, before != nil, finalContent)
		}
	}
	if err := rejectIfSyntaxUnhealthy(ctx, input.operation(), path, before, finalContent); err != nil {
		return WriteResult{}, err
	}
	landed, err := land(finalContent)
	if err != nil {
		return WriteResult{}, err
	}
	captureFileEdit(tctx, resolved, textEdit{before: before, after: finalContent})
	afterSuccessfulMutationResolved(ctx, tctx, resolved)
	return WriteResult{Path: path, Appended: input.Append, InputBytes: len(input.Content), ResultBytes: len(finalContent),
		Accepted: true, Saved: !landed.editor || landed.saved, HeldVersionID: landed.heldVersionID,
		PublicationError: landed.publicationError, Note: landed.note(),
		DocumentID: landed.documentID, AcceptedRevision: landed.acceptedRevision, PublishedSHA256: landed.publishedSHA256}, nil
}

func (input WriteInput) operation() string {
	if input.Operation != "" {
		return input.Operation
	}
	return "write"
}

func unsupportedWriteAdmission() error {
	return &toolrejection.ToolReject{Code: policycode.CommandNativeFormUnsupported, Data: map[string]any{"operation": "write", "admission": "unknown"}}
}

// SettlementRevisions are the accepted and published revisions a program
// receipt records for this write; published is empty until the file holds it.
func (result WriteResult) SettlementRevisions() (accepted, published string) {
	if result.PublishedSHA256 != "" {
		published = "sha256:" + result.PublishedSHA256
	}
	accepted = published
	if result.DocumentID != "" {
		accepted = fmt.Sprintf("document:%s@%d", result.DocumentID, result.AcceptedRevision)
	}
	return accepted, published
}
