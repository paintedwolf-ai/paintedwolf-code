package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

var ErrDatabaseDestinationScope = errors.New("destination outside the current write scope")
var ErrDatabaseDestinationCapture = errors.New("destination revision unavailable")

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
			if err == nil {
				abs = filepath.Join(dir, filepath.FromSlash(h.Path))
			}
		}
	}
	if abs == "" {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, workspace.ErrUnavailable
	}
	resolved, err := projectpaths.ResolveReview(ctx, e.Boundary, tc, abs)
	if err != nil || resolved.Root.ID != entry.RootID() {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, workspace.ErrUnavailable
	}
	if e.Boundary == nil || assertResolvedProfileWriteScope(ctx, e.Boundary, tc, resolved, h.Path, "command") != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, ErrDatabaseDestinationScope
	}
	st, pin, err := captureDestinationRevision(ctx, tc, resolved)
	if err != nil {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, ErrDatabaseDestinationCapture
	}
	if !capturedPin(pin, toolcontract.DestinationRevision) || pin.RootID != entry.RootID() || pin.Path != h.Path || pin.ContentSHA256 != h.Digest || h.Digest == "" {
		return projectpaths.Resolved{}, sourceview.Text{}, toolcontract.ExecutionRevision{}, workspace.ErrStale
	}
	return resolved, st, pin, nil
}
