package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

var ErrDatabaseDestinationScope = shell.Classify(shell.Admission, errors.New("destination outside the current write scope"))
var ErrDatabaseDestinationCapture = errors.New("destination revision unavailable")

// destinationCaptureFailure tells a file that no longer holds reviewable text
// from one the host could not read.
func destinationCaptureFailure(err error) error {
	var rejected *toolrejection.ToolReject
	if errors.Is(err, fs.ErrNotExist) || errors.As(err, &rejected) {
		return fmt.Errorf("%w: %w", ErrDatabaseDestinationCapture, workspace.ErrStale)
	}
	return fmt.Errorf("%w: %w", ErrDatabaseDestinationCapture, workspace.Unreadable(err))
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
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, workspace.ErrUnavailable
	}
	resolved, err := projectpaths.ResolveReview(ctx, e.Boundary, tc, abs)
	if canceled := ctx.Err(); canceled != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, canceled
	}
	if err != nil || resolved.Root.ID != entry.RootID() {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, workspace.ErrUnavailable
	}
	if e.Boundary == nil || assertResolvedProfileWriteScope(ctx, e.Boundary, tc, resolved, h.Path, "command") != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, ErrDatabaseDestinationScope
	}
	st, pin, err := captureDestinationRevision(ctx, tc, resolved)
	if err != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, destinationCaptureFailure(err)
	}
	if !capturedPin(pin, toolcontract.DestinationRevision) || pin.RootID != entry.RootID() || pin.Path != h.Path || pin.ContentSHA256 != h.Digest || h.Digest == "" {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, workspace.ErrStale
	}
	return resolved, st, pin, nil
}
