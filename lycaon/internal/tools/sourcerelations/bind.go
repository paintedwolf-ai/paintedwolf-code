// Package sourcerelations backs the root-database source_files, source_changes,
// source_lines, and source_diff relations and stored version files
// from internal/sourceledger.
package sourcerelations

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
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
	// OutputDir is the session folder stored versions are read from. Without one
	// a row names no version file.
	OutputDir    string
	History      tools.SourceHistory
	SettleBudget time.Duration
	TreeBudget   time.Duration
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

// VersionPath is the absolute path a version of a file is read from. A row
// returns it whole, so any program can open it from any folder.
func VersionPath(outputDir, version, label, rel string) string {
	version = strings.TrimSpace(version)
	label = strings.TrimSpace(label)
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	if version == "" || label == "" || rel == "" || rel == "." {
		return ""
	}
	abs, err := projectroot.SessionPath(outputDir, path.Join("versions", version, label, rel))
	if err != nil {
		return ""
	}
	return abs
}

// StoredVersionRel recognizes an operand that names a version file, by its
// absolute path or its @output address, and returns its path in the output
// folder. The versions folder itself counts, because nothing may read the files
// earlier calls left there. Every way to open a version asks here.
func StoredVersionRel(outputDir, operand string) (string, bool) {
	area, rel, ok := projectroot.SessionAddress(operand)
	if outputDir = strings.TrimSpace(outputDir); !ok && outputDir != "" && filepath.IsAbs(operand) {
		areas := projectroot.SessionAreas{Output: fspath.CanonicalPath(outputDir)}
		if display, under := areas.DisplayAbs(fspath.CanonicalPath(operand), "@"); under {
			area, rel, ok = projectroot.SessionAddress(display)
		}
	}
	if !ok || area != projectroot.VirtualOutputLabel {
		return "", false
	}
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	return rel, rel == "versions" || strings.HasPrefix(rel, "versions/")
}

// VersionRef is a parsed versions/<version>/<label>/<path> reference.
type VersionRef struct {
	Version string
	Label   string
	RelPath string
}

// OutputRel returns the canonical relative path inside @output for this version reference.
func (r VersionRef) OutputRel() string {
	return path.Join("versions", r.Version, r.Label, r.RelPath)
}

// VersionPathKind classifies a path relative to @output with respect to the
// reserved versions/ namespace.
type VersionPathKind int

const (
	// VersionPathOutside reports a cleaned path outside versions/.
	VersionPathOutside VersionPathKind = iota
	// VersionPathReserved reports "versions" or a path inside versions/ that is
	// not a complete versions/<id>/<root>/<file> address.
	VersionPathReserved
	// VersionPathValid reports a complete versions/<id>/<root>/<file> address.
	VersionPathValid
)

// ClassifyVersionPath cleans outputRel with path.Clean (preserving exact file
// names without trimming spaces) and classifies it into outside versions/,
// reserved inside versions/, or a valid version address.
func ClassifyVersionPath(outputRel string) (VersionRef, string, VersionPathKind) {
	clean := path.Clean(strings.TrimLeft(outputRel, "/"))
	if clean == "versions" {
		return VersionRef{}, clean, VersionPathReserved
	}
	rest, ok := strings.CutPrefix(clean, "versions/")
	if !ok {
		return VersionRef{}, clean, VersionPathOutside
	}
	version, afterVersion, ok := strings.Cut(rest, "/")
	if !ok || version == "" || version == "." || version == ".." {
		return VersionRef{}, clean, VersionPathReserved
	}
	label, relPath, ok := strings.Cut(afterVersion, "/")
	if !ok || label == "" || label == "." || label == ".." || relPath == "" || relPath == "." {
		return VersionRef{}, clean, VersionPathReserved
	}
	return VersionRef{
		Version: version,
		Label:   label,
		RelPath: relPath,
	}, clean, VersionPathValid
}

// ParseVersionPath parses a relative path inside the output folder (starting with "versions/").
// Returns ok=false for paths outside versions/ or incomplete/malformed segments.
func ParseVersionPath(outputRel string) (VersionRef, bool) {
	ref, _, kind := ClassifyVersionPath(outputRel)
	return ref, kind == VersionPathValid
}

func (b *rootBinder) withHistory(h tools.SourceHistory) *rootBinder {
	cp := *b
	cp.cfg.History = h
	return &cp
}

// readWithWindowGaps settles finished commands, opens one ledger read view for
// read, lists open windows on both sides of the read, optionally finalizes rows
// with the post-read open windows, and attaches any settling/incomplete window gaps.
func readWithWindowGaps[T any](
	ctx context.Context,
	b *rootBinder,
	read func(view *rootBinder) ([]T, []recordrelations.Incomplete, error),
	finalize func(rows []T, open map[string]bool),
) ([]T, []recordrelations.Incomplete, error) {
	before := b.settle(ctx)
	hist, closeView, err := b.cfg.History.OpenReadView(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = closeView() }()
	rows, gaps, readErr := read(b.withHistory(hist))
	closeErr := closeView()
	if readErr != nil {
		return nil, nil, readErr
	}
	if closeErr != nil {
		return nil, nil, closeErr
	}
	open, winGaps := b.windowGaps(before)
	if finalize != nil {
		finalize(rows, open)
	}
	return rows, append(winGaps, gaps...), nil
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
// If either observation marks a command incomplete, it is reported as unrecorded.
func (b *rootBinder) windowGaps(before []sourceledger.SessionWindow) (map[string]bool, []recordrelations.Incomplete) {
	open := map[string]bool{}
	incomplete := map[string]bool{}
	for _, w := range slices.Concat(before, b.openWindows()) {
		open[w.ID] = true
		if w.Incomplete {
			incomplete[w.ID] = true
		}
	}
	var settling, failed int64
	for id := range open {
		if incomplete[id] {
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

// withheld reports records of this root that the reader may not see.
func (b *rootBinder) withheld() recordrelations.Incomplete {
	return recordrelations.Incomplete{Reason: recordrelations.ReasonWithheld, Subject: b.label(), Count: 1}
}

// pathGap reports a named path the ledger never recorded, since no rows would
// read as an unchanged file.
func (b *rootBinder) pathGap(ctx context.Context, relPath string) ([]recordrelations.Incomplete, error) {
	_, err := resolveRecordedFile(ctx, b.cfg.History.Files, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, relPath)
	if isHistoryMissing(err) {
		return []recordrelations.Incomplete{unrecorded(relPath)}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("recorded file %s: %w", relPath, err)
	}
	return nil, nil
}

// treeGap reports a worker folder that could not be compared with its start.
// A cancelled statement fails instead; deadline exceeded reports budget; any
// other read or starting-state failure reports ledger_unavailable on subject.
func treeGap(ctx context.Context, err error, subject string) ([]recordrelations.Incomplete, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: subject, Count: 1}}, nil
	}
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: subject, Count: 1}}, nil
}

func (b *rootBinder) sessionFloor(ctx context.Context) (int64, bool, error) {
	if b.cfg.WorkspaceKind == api.SourceWorkspaceKindWorker {
		return 0, true, nil
	}
	return b.cfg.History.Files.SessionActivityFloor(ctx, b.cfg.ProjectID, b.cfg.SessionID)
}

func (b *rootBinder) storedVersions(ctx context.Context, versionIDs []string) (map[string]sourceledger.StoredVersion, error) {
	slices.Sort(versionIDs)
	versionIDs = slices.DeleteFunc(slices.Compact(versionIDs), func(id string) bool { return strings.TrimSpace(id) == "" })
	if len(versionIDs) == 0 {
		return nil, nil
	}
	return b.cfg.History.Files.StoredVersions(ctx, b.cfg.ProjectID, versionIDs)
}

func (b *rootBinder) storedVersionPath(stored map[string]sourceledger.StoredVersion, versionID, selector, relPath string) *string {
	version, ok := stored[versionID]
	if !ok || version.RootID != "" && version.RootID != b.cfg.Root.ID || relPath != "" && version.Path != "" && version.Path != relPath {
		return nil
	}
	return optString(VersionPath(b.cfg.OutputDir, selector, b.label(), relPath))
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
