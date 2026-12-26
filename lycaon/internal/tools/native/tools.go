package native

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
)

const coordinatorProfileID = "coordinator"

// WriteTool writes file contents atomically within the sandbox.
type WriteTool struct {
	Boundary     *sandbox.Boundary
	ContentApply ContentApplyGate
}

// ContentReview holds a single required review prepared before the kind of
// file change is chosen. A nil ContentReview means no review is needed.
type ContentReview interface {
	ApproveText(ctx context.Context, before *string, after string, tctx tools.ToolContext) (string, error)
	ApproveRemoval(ctx context.Context, before *string, tctx tools.ToolContext) error
	ApproveBinary(ctx context.Context, beforeSummary *string, afterSummary string, tctx tools.ToolContext) error
}

// ContentApplyGate decides once whether a proposed file change requires review
// and returns a ContentReview handle to prompt before the file changes.
type ContentApplyGate interface {
	PrepareReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) (ContentReview, error)
}

func prepareContentReview(ctx context.Context, gate ContentApplyGate, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) (ContentReview, error) {
	if gate == nil {
		return nil, nil
	}
	return gate.PrepareReview(ctx, tool, resolved, tctx)
}

func (t *WriteTool) Name() string { return "write" }

func (t *WriteTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	ctx, err := tools.WithSyntaxOverride(ctx, args)
	if err != nil {
		return "", err
	}
	path, _ := args["path"].(string)
	content, _ := args["content"].(string)
	appendMode, _ := args["append"].(bool)
	result, err := t.Apply(ctx, WriteInput{Path: path, Content: content, Append: appendMode, Admission: WriteConversational}, tctx)
	if err != nil {
		return "", err
	}
	return result.Receipt(), nil
}

// textEdit is one landed change to a file's text.
type textEdit struct {
	before  *string
	after   string
	deleted bool
}

// DecodeEditableText validates raw bytes with the native text gateway's codec
// and mutation budget. Binary, unsupported, or oversized payloads return false.
func DecodeEditableText(raw []byte) (string, bool) {
	text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(readcaps.MaxMutationBytes))
	if err != nil {
		return "", false
	}
	return text, true
}

// RecordFileEdit records a landed text change on the call's outputs with the
// same secret-reference screening and snapshot bounds as native writes.
func RecordFileEdit(tctx tools.ToolContext, rootID, path string, before *string, after string, deleted bool) {
	recordFileEdit(tctx, api.FileEditSnapshot{RootID: rootID, Path: path, Deleted: deleted}, before, after)
}

func recordFileEdit(tctx tools.ToolContext, recorded api.FileEditSnapshot, before *string, after string) {
	if tctx.Effects.Out == nil || strings.TrimSpace(recorded.Path) == "" {
		return
	}
	// The recorded edit names each value this call resolved by its reference.
	if before != nil {
		referenced := tctx.Effects.Secrets.ReferenceEchoes(*before)
		recorded.Before = &referenced
	}
	recorded.After = tctx.Effects.Secrets.ReferenceEchoes(after)
	tctx.Effects.Out.RecordFileEdit(recorded)
}

// captureFileEdit records a landed text change on the call's outputs. A file
// under an attached root is named by that root and its path within it; one in
// a registered checkout outside them also names that checkout.
func captureFileEdit(tctx tools.ToolContext, resolved projectpaths.Resolved, edit textEdit) {
	if tctx.Effects.Out == nil || strings.TrimSpace(resolved.DisplayPath) == "" {
		return
	}
	recorded := api.FileEditSnapshot{Path: resolved.DisplayPath, Deleted: edit.deleted}
	if resolved.Root.ID != "" && resolved.ScopeRel != "" {
		recorded.RootID, recorded.Path = resolved.Root.ID, resolved.ScopeRel
	} else if root, rel, ok := tctx.SourceLocation(resolved.Abs); ok && rel != "" {
		recorded.RootID, recorded.Path = root.ID, rel
	} else if checkout, ok := tctx.CheckoutFileLocation(resolved.Abs); ok {
		recorded.Checkout = &checkout
	}
	recordFileEdit(tctx, recorded, edit.before, edit.after)
}

// verifyTextWriteBase compares the destination immediately before replacement.
// An empty hash is the new-file expectation and refuses a path created after
// resolution; a hash refuses any byte change since the validated snapshot,
// which was loaded within the mutation budget.
func verifyTextWriteBase(target fseffect.Target, fullPath, baseSHA256 string) error {
	if baseSHA256 == "" {
		if _, err := target.Lstat(); os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return fmt.Errorf("stat write base: %w", err)
		}
		return &toolrejection.ToolReject{Code: policycode.TextWriteConflict, Data: map[string]any{"path": fullPath, "text_base_changed": true}}
	}
	currentFile, err := target.Open()
	if err != nil {
		return &toolrejection.ToolReject{Code: policycode.TextWriteConflict, Data: map[string]any{"path": fullPath}}
	}
	defer func() { _ = currentFile.Close() }()
	info, err := currentFile.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > readcaps.MaxMutationBytes {
		return &toolrejection.ToolReject{Code: policycode.TextWriteConflict, Data: map[string]any{"path": fullPath}}
	}
	current, err := io.ReadAll(io.LimitReader(currentFile, readcaps.MaxMutationBytes+1))
	if err != nil {
		return &toolrejection.ToolReject{Code: policycode.TextWriteConflict, Data: map[string]any{"path": fullPath}}
	}
	if textfile.SHA256(current) != baseSHA256 {
		return &toolrejection.ToolReject{Code: policycode.TextWriteConflict, Data: map[string]any{"path": fullPath, "text_base_changed": true}}
	}
	return nil
}
