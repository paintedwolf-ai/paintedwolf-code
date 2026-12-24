package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// destinationFailure tells a file that was read and no longer holds what a
// proposal was made from, from one that cannot be changed as it is and one the
// host could not read.
func destinationFailure(err error) error {
	var conflict *ExecutionRevisionConflict
	if errors.As(err, &conflict) {
		if conflict.Cause == nil {
			return workspace.ErrSourceChanged
		}
		err = conflict.Cause
	}
	rejected := toolrejection.AsToolReject(err)
	switch {
	case err == nil:
		return nil
	case projectpaths.RefusedFor(err, projectpaths.OperandReadOnlyFile):
		return &workspace.SourceError{Reason: relation.ReasonDestinationReadOnly}
	case errors.Is(err, fs.ErrNotExist), conflictsWithPin(err) && (rejected == nil || rejected.Data["text_base_changed"] == true):
		return workspace.ErrSourceChanged
	case rejected == nil || rejected.Code == policycode.TextWriteConflict:
		// A conflict without a changed base means that the base was not read.
		return workspace.Unreadable(err)
	case rejected.Code == policycode.EditFileTooLarge:
		return &workspace.SourceError{Reason: relation.ReasonDestinationTooLarge}
	}
	return workspace.ErrSourceChanged
}

// publicationFailure is destinationFailure for a step that also asks whether
// this chat may make the change. An answer that already has a meaning stays.
func publicationFailure(err error) error {
	if err == nil || shell.Kind(err) != shell.Execution {
		return err
	}
	var conflict *ExecutionRevisionConflict
	if outsideScope(err) {
		return &workspace.SourceError{Reason: relation.ReasonDestinationScope}
	}
	rejected := toolrejection.AsToolReject(err)
	if rejected == nil || errors.As(err, &conflict) || rejected.Code == policycode.TextWriteConflict || rejected.Code == policycode.EditFileTooLarge {
		return destinationFailure(err)
	}
	return &workspace.SourceError{Reason: relation.ReasonDestinationScope}
}

// refusedOr keeps a decision about a path and reports any other failure as a
// failed read.
func refusedOr(err error, reason relation.ReviewReason) error {
	var rejected *toolrejection.ToolReject
	var path *projectpaths.PathError
	if errors.As(err, &rejected) || errors.As(err, &path) || errors.Is(err, projectroot.ErrPathEscape) || outsideScope(err) {
		return &workspace.SourceError{Reason: reason}
	}
	return workspace.Unreadable(err)
}

// outsideScope reports that the profile of this chat may not reach the path.
func outsideScope(err error) bool {
	var scope *sandbox.ScopeError
	return errors.As(err, &scope)
}

func (e ExecutionRevisions) DatabaseBases(ctx context.Context, tc tools.ToolContext, entry workspace.Entry, p relation.Preview) ([]string, error) {
	var bases []string
	previous := ""
	for _, h := range p.Hunks {
		if h.Path != "" && h.Path == previous {
			continue
		}
		_, _, pin, err := e.databaseBase(ctx, tc, entry, h)
		if err != nil {
			return nil, err
		}
		bases = append(bases, databaseRevision(pin))
		previous = h.Path
	}
	return bases, nil
}
func databaseRevision(pin toolcontract.ExecutionRevision) string {
	payload, _ := literaljson.Marshal(pin)
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}
func (e ExecutionRevisions) databaseBase(ctx context.Context, tc tools.ToolContext, entry workspace.Entry, h relation.Hunk) (projectpaths.Resolved, sourceview.Text, toolcontract.ExecutionRevision, error) {
	var abs string
	if fs.ValidPath(h.Path) && filepath.IsLocal(filepath.FromSlash(h.Path)) && !strings.Contains(h.Path, "\\") && h.Path != "." && !tc.Source.AskMode && !tc.Source.ReadOnly {
		for _, root := range tc.Source.Roots {
			if root.ID != entry.RootID() || root.Outside {
				continue
			}
			dir, err := tools.CallerRootDir(tc, root)
			if err != nil {
				return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, workspace.Unreadable(err)
			}
			abs = filepath.Join(dir, filepath.FromSlash(h.Path))
		}
	}
	if abs == "" {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, &workspace.SourceError{Reason: relation.ReasonDestinationUnavailable}
	}
	resolved, err := projectpaths.ResolveReview(ctx, e.Boundary, tc, abs)
	if canceled := ctx.Err(); canceled != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, canceled
	}
	if err != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, refusedOr(err, relation.ReasonDestinationUnavailable)
	}
	if resolved.Root.ID != entry.RootID() || e.Boundary == nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, &workspace.SourceError{Reason: relation.ReasonDestinationUnavailable}
	}
	if err := assertResolvedProfileWriteScope(ctx, e.Boundary, tc, resolved, h.Path, "command"); err != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, refusedOr(err, relation.ReasonDestinationScope)
	}
	st, pin, err := captureDestinationRevision(ctx, tc, resolved)
	if err != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, destinationFailure(err)
	}
	if pin.Representation == toolcontract.OriginalEncodedBytes && pin.ContentBytes > readcaps.MaxMutationBytes {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, &workspace.SourceError{Reason: relation.ReasonDestinationTooLarge}
	}
	if !capturedPin(pin, toolcontract.DestinationRevision) || pin.RootID != entry.RootID() || pin.Path != h.Path || pin.ContentSHA256 != h.Digest || h.Digest == "" {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, workspace.ErrSourceChanged
	}
	return resolved, st, pin, nil
}
