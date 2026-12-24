// Package sourcerelations backs the root-database source_files, source_changes,
// source_lines, and source_diff relations and @output/versions/ materialization
// from internal/sourceledger.
package sourcerelations

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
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
	QueryRootEffects(ctx context.Context, q sourceledger.RootEffectsQuery) (sourceledger.RootEffectsSnapshot, error)
}

// Readable compiles the path filter one profile has over one root.
type Readable func(context.Context) (func(relPath string) bool, error)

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
	// Readable returns the profile's path filter for this root. Its rows and
	// text leave out every path the filter refuses.
	Readable Readable
	// WorkerRecords names the worker behind each round, by job id. A row whose
	// worker is unknown carries no worker_id.
	WorkerRecords func(ctx context.Context, jobIDs []string) (map[string]string, error)
}

// BindRoot registers source_files, source_changes, source_lines, and source_diff
// on readers for one visible root database. Without a path filter it binds nothing.
func BindRoot(readers *recordrelations.Readers, cfg RootConfig) {
	if readers == nil || cfg.Root.ID == "" || cfg.History.Files == nil || cfg.Readable == nil {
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

// settle waits for finished commands to be recorded and returns the windows
// still open before the read.
func (b *rootBinder) settle(ctx context.Context) []sourceledger.SessionWindow {
	budget := b.cfg.SettleBudget
	if budget == 0 {
		budget = sourceledger.WindowSettleBudget
	}
	tools.AwaitClosingWindows(ctx, b.openWindows(), budget)
	return b.openWindows()
}

func (b *rootBinder) openWindows() []sourceledger.SessionWindow {
	if b.cfg.History.Windows == nil {
		return nil
	}
	return b.cfg.History.Windows.OpenSessionWindows(b.cfg.ProjectID, b.cfg.SessionID)
}

// windowGaps reports commands whose changes may be missing from a read. It
// lists windows on both sides of the read, because one can settle during it.
func (b *rootBinder) windowGaps(before []sourceledger.SessionWindow) (map[string]bool, []recordrelations.Incomplete) {
	open := map[string]bool{}
	var settling, failed int64
	for _, w := range slices.Concat(before, b.openWindows()) {
		if open[w.ID] {
			continue
		}
		open[w.ID] = true
		if w.Incomplete {
			failed++
		} else {
			settling++
		}
	}
	var gaps []recordrelations.Incomplete
	if settling > 0 {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: b.label(), Count: settling})
	}
	if failed > 0 {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: b.label(), Count: failed})
	}
	return open, gaps
}

func unrecorded(subject string) recordrelations.Incomplete {
	return recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: subject, Count: 1}
}

// treeGap reports a worker folder that could not be compared with its start.
// A cancelled statement fails instead.
func treeGap(ctx context.Context, err error, subject string) ([]recordrelations.Incomplete, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: subject, Count: 1}}, nil
	}
	return []recordrelations.Incomplete{unrecorded(subject)}, nil
}

func (b *rootBinder) sessionFloor(ctx context.Context) (int64, bool, error) {
	if b.cfg.WorkspaceKind == api.SourceWorkspaceKindWorker {
		return 0, true, nil
	}
	return b.cfg.History.Files.SessionActivityFloor(ctx, b.cfg.ProjectID, b.cfg.SessionID)
}

func (b *rootBinder) versionRetained(ctx context.Context, versionID, relPath string) (bool, error) {
	if strings.TrimSpace(versionID) == "" {
		return false, nil
	}
	ver, err := b.cfg.History.Files.ReadRestorableVersion(ctx, b.cfg.ProjectID, versionID)
	if isHistoryMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read version %s: %w", versionID, err)
	}
	return ver.State == api.SourceVersionStateContent &&
		(ver.RootID == "" || ver.RootID == b.cfg.Root.ID) &&
		(relPath == "" || ver.Path == "" || ver.Path == relPath), nil
}

// retainedVersionPath is NULL when the version's bytes are not retained.
func (b *rootBinder) retainedVersionPath(ctx context.Context, versionID, selector, relPath string) (*string, error) {
	retained, err := b.versionRetained(ctx, versionID, relPath)
	if err != nil || !retained {
		return nil, err
	}
	return optString(VersionPath(selector, b.label(), relPath)), nil
}

func shortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func optString[T ~string](s T) *T {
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
