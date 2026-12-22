// Package sourcerelations backs the root-database source_files, source_changes,
// source_lines, and source_diff relations and @output/versions/ materialization
// from internal/sourceledger.
package sourcerelations

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	// VersionSelectorBaseline names a file's state at the start of the session window.
	VersionSelectorBaseline = "baseline"
	// VersionSelectorHead names a file's latest recorded state on the caller's branch.
	VersionSelectorHead = "head"
	// StampTimeLayout matches the source_history reader's RFC 3339 UTC timestamp format.
	StampTimeLayout = time.RFC3339
)

// RootEffectsReader is the single-snapshot root-effect query implemented by
// *sourceledger.History.
type RootEffectsReader interface {
	QueryRootEffects(
		ctx context.Context,
		projectID string,
		branch sourcebranch.ID,
		rootID string,
		heldEpoch string,
		afterSeq int64,
		limit int,
	) (sourceledger.RootEffectsSnapshot, error)
}

// RootConfig scopes source-ledger relation readers to one visible root database.
type RootConfig struct {
	ProjectID     string
	SessionID     string
	Root          projectroot.RootRef
	AllRoots      []projectroot.RootRef
	Branch        sourcebranch.ID
	WorkspaceKind api.SourceWorkspaceKind
	WorkerTree    tools.SourceTree
	History       tools.SourceHistory
	SettleBudget  time.Duration
	TreeBudget    time.Duration
}

// BindRoot registers source_files, source_changes, source_lines, and source_diff
// on readers for one visible root database.
func BindRoot(readers *recordrelations.Readers, cfg RootConfig) {
	if readers == nil || cfg.Root.ID == "" || cfg.History.Files == nil {
		return
	}
	b := &rootBinder{cfg: cfg}
	readers.SourceFiles = b.readSourceFiles
	readers.SourceChanges = b.readSourceChanges
	readers.SourceLines = b.readSourceLines
	readers.SourceDiff = b.readSourceDiff
}

type rootBinder struct {
	cfg RootConfig
}

func (b *rootBinder) label() string {
	if lbl := strings.TrimSpace(b.cfg.Root.Label); lbl != "" {
		return lbl
	}
	return b.cfg.Root.ID
}

// VersionPath formats the canonical @output/versions/ operand for a version.
func VersionPath(version, label, rel string) string {
	version = strings.TrimSpace(version)
	label = strings.TrimSpace(label)
	rel = strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(rel)), "/")
	if version == "" || label == "" || rel == "" || rel == "." {
		return ""
	}
	return fmt.Sprintf("@%s/versions/%s/%s/%s", projectroot.VirtualOutputLabel, version, label, rel)
}

// VersionRef is a parsed @output/versions/<version>/<label>/<path> reference.
type VersionRef struct {
	Version string
	Label   string
	RelPath string
	Display string
}

// ParseVersionPath parses a relative path inside @output (starting with "versions/").
// Returns ok=false for paths outside versions/ or malformed segments.
func ParseVersionPath(outputRel string) (VersionRef, bool) {
	clean := path.Clean("/" + strings.TrimSpace(outputRel))
	clean = strings.TrimPrefix(clean, "/")
	rest, ok := strings.CutPrefix(clean, "versions/")
	if !ok || rest == "" {
		return VersionRef{}, false
	}
	version, afterVersion, ok := strings.Cut(rest, "/")
	if !ok || version == "" || version == "." || version == ".." {
		return VersionRef{}, false
	}
	label, relPath, ok := strings.Cut(afterVersion, "/")
	if !ok || label == "" || label == "." || label == ".." || relPath == "" || relPath == "." {
		return VersionRef{}, false
	}
	return VersionRef{
		Version: version,
		Label:   label,
		RelPath: relPath,
		Display: VersionPath(version, label, relPath),
	}, true
}

func (b *rootBinder) settleWait(ctx context.Context) (openWindows []sourceledger.SessionWindow, beforeRead []sourceledger.SessionWindow) {
	list := func() []sourceledger.SessionWindow {
		if b.cfg.History.Windows == nil {
			return nil
		}
		return b.cfg.History.Windows.OpenSessionWindows(b.cfg.ProjectID, b.cfg.SessionID)
	}
	budget := b.cfg.SettleBudget
	if budget == 0 {
		budget = sourceledger.WindowSettleBudget
	}
	tools.AwaitClosingWindows(ctx, list(), budget)
	beforeRead = list()
	return list(), beforeRead
}

func (b *rootBinder) sessionFloor(ctx context.Context) (int64, bool, error) {
	if b.cfg.WorkspaceKind == api.SourceWorkspaceKindWorker {
		return 0, true, nil
	}
	return b.cfg.History.Files.SessionActivityFloor(ctx, b.cfg.ProjectID, b.cfg.SessionID)
}

func (b *rootBinder) versionRetained(ctx context.Context, versionID, relPath string) bool {
	if strings.TrimSpace(versionID) == "" || b.cfg.History.Files == nil {
		return false
	}
	ver, err := b.cfg.History.Files.ReadRestorableVersion(ctx, b.cfg.ProjectID, versionID)
	if err != nil {
		return false
	}
	if ver.State != "content" {
		return false
	}
	if ver.RootID != "" && ver.RootID != b.cfg.Root.ID {
		return false
	}
	if relPath != "" && ver.Path != "" && ver.Path != relPath {
		return false
	}
	return true
}

func (b *rootBinder) retainedVersionPath(ctx context.Context, versionID, selector, relPath string) *string {
	if !b.versionRetained(ctx, versionID, relPath) {
		return nil
	}
	if selector == "" {
		selector = versionID
	}
	p := VersionPath(selector, b.label(), relPath)
	if p == "" {
		return nil
	}
	return &p
}

func shortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optInt64(n int) *int64 {
	if n == 0 {
		return nil
	}
	v := int64(n)
	return &v
}

// isHistoryMissing reports whether err represents absent ledger history.
func isHistoryMissing(err error) bool {
	return errors.Is(err, sourceledger.ErrHistoryNotFound) || errors.Is(err, sourceledger.ErrVersionUnavailable)
}
