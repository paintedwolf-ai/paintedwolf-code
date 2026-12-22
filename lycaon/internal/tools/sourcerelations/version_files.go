package sourcerelations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecordsReachEvaluator is the authoritative reach seam implemented by *sandbox.Boundary.
type RecordsReachEvaluator interface {
	RecordsReach(
		ctx context.Context,
		sessionID string,
		profileID string,
		allowed map[recordrelations.Kind]bool,
		denied map[recordrelations.Kind]bool,
		top recordrelations.Topology,
	) (recordrelations.Reach, bool)
}

// ResolveVersionReach computes the one authoritative recordrelations.Reach for
// version-file access across shell, Python, and installed-program launch surfaces.
func ResolveVersionReach(ctx context.Context, eval RecordsReachEvaluator, tctx tools.ToolContext) *recordrelations.Reach {
	if eval == nil {
		return nil
	}
	visibleRoots := make(map[string]bool, len(tctx.Source.Roots))
	for _, r := range tctx.Source.Roots {
		if !r.Outside && r.ID != "" {
			visibleRoots[r.ID] = true
		}
	}
	top := recordrelations.Topology{
		SessionID:    tctx.Identity.SessionID,
		IsWorker:     tctx.Source.WorkerBranchRoot != "",
		VisibleRoots: visibleRoots,
	}
	if reach, ok := eval.RecordsReach(ctx, tctx.Identity.SessionID, tctx.ProfileID(), nil, nil, top); ok {
		return &reach
	}
	return nil
}

// VersionMeta identifies the historical version materialized at a version file path.
type VersionMeta struct {
	RootID    string
	Label     string
	RelPath   string
	VersionID string
	Selector  string
	SHA256    string
}

// VersionNotRetainedError reports that a requested @output/versions/ file has no
// retained bytes in the source ledger (evicted, absent, directory, or withheld).
type VersionNotRetainedError struct {
	VersionPath string
	SourcePath  string
	Version     string
	RootLabel   string
}

func (e *VersionNotRetainedError) Error() string {
	return fmt.Sprintf("version %s for %s is not retained", e.Version, e.SourcePath)
}

// ToolReject builds the structured READ_PATH_NOT_FOUND rejection carrying the
// version_not_retained fact for host utilities and Python.
func (e *VersionNotRetainedError) ToolReject(tool string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code: "READ_PATH_NOT_FOUND",
		Data: map[string]any{
			"tool":                 tool,
			"path":                 e.SourcePath,
			"version_path":         e.VersionPath,
			"version_not_retained": true,
		},
	}
}

// MaterializeVersionFile resolves and writes an @output/versions/<version>/<label>/<path>
// file on first use as a confined, regular, read-only file verified by digest.
//
// Authority rules:
//   - If the root record kind is withheld, returns COMMAND_RECORDS_NOT_AVAILABLE.
//   - If <label> does not match a visible root (including hidden roots), creates no
//     file and returns os.ErrNotExist without revealing the hidden root.
//   - Explicit version_id lookups enforce branch visibility: trunk readers see only
//     trunk versions; worker readers see their own branch and authorized shared trunk
//     ancestry, never another worker branch.
//   - If the version is unretained or withheld, creates no file and returns
//     *VersionNotRetainedError.
func MaterializeVersionFile(
	ctx context.Context,
	tctx tools.ToolContext,
	reach *recordrelations.Reach,
	outputDir string,
	outputRel string,
) (string, VersionMeta, error) {
	ref, ok := ParseVersionPath(outputRel)
	if !ok {
		return "", VersionMeta{}, os.ErrNotExist
	}
	if reach != nil && !reach.AllowsKind(recordrelations.KindRoot) {
		reader := "person"
		if tctx.Source.WorkerBranchRoot != "" {
			reader = "coordinator"
		}
		return "", VersionMeta{}, &toolrejection.ToolReject{
			Code: "COMMAND_RECORDS_NOT_AVAILABLE",
			Data: map[string]any{
				"path":           ref.Display,
				"records_kind":   string(recordrelations.KindRoot),
				"records_reader": reader,
			},
		}
	}
	root, visible := findVisibleRootByLabel(tctx.Source.Roots, ref.Label)
	if !visible {
		// Hidden or unknown root: no file, no error revealing it.
		return "", VersionMeta{}, os.ErrNotExist
	}
	if reach != nil && len(reach.Topology.VisibleRoots) > 0 && !reach.Topology.VisibleRoots[root.ID] {
		return "", VersionMeta{}, os.ErrNotExist
	}
	ledger := tctx.Source.History
	if ledger.Files == nil {
		return "", VersionMeta{}, &VersionNotRetainedError{
			VersionPath: ref.Display, SourcePath: ref.RelPath, Version: ref.Version, RootLabel: ref.Label,
		}
	}
	branch, err := tctx.SourceBranch(root.ID)
	if err != nil {
		return "", VersionMeta{}, os.ErrNotExist
	}
	ver, err := resolveVersionForFile(ctx, tctx, ledger, root.ID, branch, ref)
	if err != nil {
		if isHistoryMissing(err) {
			return "", VersionMeta{}, &VersionNotRetainedError{
				VersionPath: ref.Display, SourcePath: ref.RelPath, Version: ref.Version, RootLabel: ref.Label,
			}
		}
		return "", VersionMeta{}, err
	}
	if !versionAuthorizedOnBranch(ver, root.ID, ref.RelPath, branch) {
		return "", VersionMeta{}, &VersionNotRetainedError{
			VersionPath: ref.Display, SourcePath: ref.RelPath, Version: ref.Version, RootLabel: ref.Label,
		}
	}
	if ver.State != "content" {
		return "", VersionMeta{}, &VersionNotRetainedError{
			VersionPath: ref.Display, SourcePath: ref.RelPath, Version: ref.Version, RootLabel: ref.Label,
		}
	}
	sum := sha256.Sum256(ver.Content)
	gotSHA := hex.EncodeToString(sum[:])
	if ver.SHA256 != "" && !strings.EqualFold(gotSHA, ver.SHA256) {
		return "", VersionMeta{}, fmt.Errorf("version %s digest mismatch: got %s want %s", ver.ID, gotSHA, ver.SHA256)
	}

	cleanOutput := filepath.Clean(outputDir)
	relSlash := filepath.FromSlash(outputRel)
	absTarget := filepath.Join(cleanOutput, relSlash)
	meta := VersionMeta{
		RootID: root.ID, Label: ref.Label, RelPath: ref.RelPath,
		VersionID: ver.ID, Selector: ref.Version, SHA256: gotSHA,
	}
	if valid, needsCleanup := checkConfinedReadOnlyVersion(cleanOutput, relSlash, gotSHA); valid {
		return absTarget, meta, nil
	} else if needsCleanup {
		// Remove a stray symlink or writable cache entry through the confined root
		// before publishing a fresh read-only regular file.
		if dirRoot, openErr := os.OpenRoot(cleanOutput); openErr == nil {
			_ = dirRoot.Remove(relSlash)
			_ = dirRoot.Close()
		}
	}
	res, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: cleanOutput, Rel: relSlash},
		Source:   bytes.NewReader(ver.Content),
		Mode:     0o444,
		DirMode:  0o750,
	})
	if err != nil {
		return "", VersionMeta{}, fmt.Errorf("materialize version file %s: %w", ref.Display, err)
	}
	if res.SHA256 != "" && !strings.EqualFold(res.SHA256, gotSHA) {
		return "", VersionMeta{}, fmt.Errorf("materialized version file %s digest mismatch", ref.Display)
	}
	return absTarget, meta, nil
}

// checkConfinedReadOnlyVersion verifies that outputRel inside cleanOutput is a
// confined regular file (never a symlink), strictly read-only (no write bits),
// and matches expectedSHA. needsCleanup is true when an invalid entry (such as
// a symlink or writable file) occupies the path and should be replaced.
func checkConfinedReadOnlyVersion(cleanOutput, relPath, expectedSHA string) (valid bool, needsCleanup bool) {
	dirRoot, err := os.OpenRoot(cleanOutput)
	if err != nil {
		return false, false
	}
	defer func() { _ = dirRoot.Close() }()

	info, err := dirRoot.Lstat(relPath)
	if err != nil {
		return false, false
	}
	if !info.Mode().IsRegular() {
		return false, true
	}
	if info.Mode().Perm()&0o222 != 0 {
		return false, true
	}
	f, err := dirRoot.Open(relPath)
	if err != nil {
		return false, true
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, true
	}
	if hex.EncodeToString(h.Sum(nil)) != expectedSHA {
		return false, true
	}
	return true, false
}

// versionAuthorizedOnBranch proves that a resolved version belongs to the
// requested root, path, and an authorized branch for the caller.
// Trunk readers see only trunk versions; worker readers see their own branch
// and shared trunk ancestry, never another worker's private branch.
func versionAuthorizedOnBranch(ver sourceledger.RestorableVersion, rootID, relPath string, callerBranch sourcebranch.ID) bool {
	if ver.RootID != "" && ver.RootID != rootID {
		return false
	}
	if ver.Path != "" && ver.Path != relPath {
		return false
	}
	if ver.BranchID == callerBranch {
		return true
	}
	// A worker branch may read shared trunk ancestry, never a sibling worker branch.
	if callerBranch.IsWorker() && ver.BranchID == sourcebranch.Trunk {
		return true
	}
	return false
}

// StageExternalVersionArgs materializes ONLY the @output/versions/ paths
// explicitly named in an installed program's expanded arguments into a fresh
// per-launch read-only directory, rewriting those arguments to the staged files.
// A prior launch's files or paths computed by the program itself are never exposed.
func StageExternalVersionArgs(
	ctx context.Context,
	eval RecordsReachEvaluator,
	tctx tools.ToolContext,
	argv []string,
) ([]string, func(), error) {
	noop := func() {}
	outputDir := strings.TrimSpace(tctx.Host.SessionOutputDir)
	if outputDir == "" || len(argv) <= 1 {
		return argv, noop, nil
	}
	cleanOutput := filepath.Clean(outputDir)
	var stageDir string
	var rewritten []string
	var reach *recordrelations.Reach
	reachResolved := false

	for i := 1; i < len(argv); i++ {
		rel, ok := extractOutputVersionRel(cleanOutput, argv[i])
		if !ok {
			continue
		}
		if !reachResolved {
			reach = ResolveVersionReach(ctx, eval, tctx)
			reachResolved = true
		}
		if stageDir == "" {
			dir, err := os.MkdirTemp(cleanOutput, ".launch-versions-*")
			if err != nil {
				return nil, noop, fmt.Errorf("create launch version staging dir: %w", err)
			}
			stageDir = dir
		}
		absStaged, _, err := MaterializeVersionFile(ctx, tctx, reach, stageDir, rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Point the argument at the absent staged path so the installed
				// program never falls back to a file from an earlier launch.
				if rewritten == nil {
					rewritten = append([]string(nil), argv...)
				}
				rewritten[i] = filepath.Join(stageDir, filepath.FromSlash(rel))
				continue
			}
			if _, notRetained := IsVersionNotRetained(err); notRetained {
				if rewritten == nil {
					rewritten = append([]string(nil), argv...)
				}
				rewritten[i] = filepath.Join(stageDir, filepath.FromSlash(rel))
				continue
			}
			_ = os.RemoveAll(stageDir)
			return nil, noop, err
		}
		if rewritten == nil {
			rewritten = append([]string(nil), argv...)
		}
		rewritten[i] = absStaged
	}
	if stageDir == "" {
		return argv, noop, nil
	}
	cleanup := func() {
		// Make staged read-only files removable before deleting the temp dir.
		_ = filepath.WalkDir(stageDir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
		_ = os.RemoveAll(stageDir)
	}
	return rewritten, cleanup, nil
}

func extractOutputVersionRel(cleanOutputDir, arg string) (string, bool) {
	if area, rel, ok := projectroot.SessionAddress(arg); ok && area == projectroot.VirtualOutputLabel {
		if strings.HasPrefix(rel, "versions/") {
			return rel, true
		}
		return "", false
	}
	if !filepath.IsAbs(arg) {
		return "", false
	}
	rel, err := filepath.Rel(cleanOutputDir, filepath.Clean(arg))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	slash := filepath.ToSlash(rel)
	if strings.HasPrefix(slash, "versions/") {
		return slash, true
	}
	return "", false
}

func findVisibleRootByLabel(roots []projectroot.RootRef, label string) (projectroot.RootRef, bool) {
	for _, r := range roots {
		if r.Outside || r.ID == "" {
			continue
		}
		rLabel := strings.TrimSpace(r.Label)
		if rLabel == "" {
			rLabel = r.ID
		}
		if strings.EqualFold(rLabel, label) || r.ID == label {
			return r, true
		}
	}
	return projectroot.RootRef{}, false
}

func resolveVersionForFile(
	ctx context.Context,
	tctx tools.ToolContext,
	ledger tools.SourceHistory,
	rootID string,
	branch sourcebranch.ID,
	ref VersionRef,
) (sourceledger.RestorableVersion, error) {
	versionID := ref.Version
	switch ref.Version {
	case VersionSelectorHead:
		head, err := ledger.Files.ResolveHead(ctx, tctx.Identity.ProjectID, branch, rootID, ref.RelPath)
		if err != nil {
			return sourceledger.RestorableVersion{}, err
		}
		versionID = head.VersionID
	case VersionSelectorBaseline:
		var floor int64
		if tctx.Source.SourceWorkspaceKind != api.SourceWorkspaceKindWorker {
			var known bool
			var err error
			floor, known, err = ledger.Files.SessionActivityFloor(ctx, tctx.Identity.ProjectID, tctx.Identity.SessionID)
			if err != nil {
				return sourceledger.RestorableVersion{}, err
			}
			if !known {
				return sourceledger.RestorableVersion{}, sourceledger.ErrHistoryNotFound
			}
		}
		bounds, found, err := ledger.Files.OldestPathEffectAfterOnBranch(ctx, tctx.Identity.ProjectID, branch, rootID, ref.RelPath, floor)
		if err != nil {
			return sourceledger.RestorableVersion{}, err
		}
		if found && bounds.BeforeVersionID != "" {
			versionID = bounds.BeforeVersionID
		} else {
			head, err := ledger.Files.ResolveHead(ctx, tctx.Identity.ProjectID, branch, rootID, ref.RelPath)
			if err != nil {
				return sourceledger.RestorableVersion{}, err
			}
			versionID = head.VersionID
		}
	}
	if strings.TrimSpace(versionID) == "" {
		return sourceledger.RestorableVersion{}, sourceledger.ErrHistoryNotFound
	}
	return ledger.Files.ReadRestorableVersion(ctx, tctx.Identity.ProjectID, versionID)
}

// IsVersionNotRetained reports whether err is a VersionNotRetainedError.
func IsVersionNotRetained(err error) (*VersionNotRetainedError, bool) {
	var vnr *VersionNotRetainedError
	if errors.As(err, &vnr) {
		return vnr, true
	}
	return nil, false
}
