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
	"github.com/lycaon/lycaon/internal/fspath"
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
		denied map[recordrelations.Kind]bool,
		asked map[recordrelations.Kind]bool,
		top recordrelations.Topology,
	) (recordrelations.Reach, bool)
}

// ReadScopeEvaluator is the authoritative path-read scope seam implemented by *sandbox.Boundary.
type ReadScopeEvaluator interface {
	AssertReadScope(ctx context.Context, projectDir, relPath, profileID string) error
}

// RecordsApprovalEvaluator is implemented by *sandbox.Boundary to supply
// effective records-category deny/ask approval rule overrides. Returning ok=false
// indicates rules are unavailable and causes version-file authority to fail closed.
type RecordsApprovalEvaluator interface {
	RecordsApprovalOverrides(ctx context.Context, projectID, projectDir, sessionID, profileID string) (denied, asked map[recordrelations.Kind]bool, ok bool)
}

// VersionBranchVisibilityReader is the source-owner lineage seam implemented by *sourceledger.History.
type VersionBranchVisibilityReader interface {
	IsVersionVisibleOnBranch(
		ctx context.Context,
		projectID string,
		branch sourcebranch.ID,
		rootID, relPath, versionID string,
		baselinePath, branchRoot string,
		roots []projectroot.RootRef,
	) (bool, error)
}

// VersionAuthority carries the positive SD04 authority required to materialize a
// version file. A zero/nil Reach or nil AssertReadScope fails closed and withholds bytes.
type VersionAuthority struct {
	Reach           *recordrelations.Reach
	AssertReadScope func(ctx context.Context, rootDir, relPath, profileID string) error
}

// ResolveVersionAuthority computes the one authoritative positive SD04 decision
// (role, effective approval rules, visible roots, and read-scope check) across
// shell, Python, and installed-program launch surfaces. Missing evaluator,
// unavailable approval rules, missing read-scope provider, or failed profile
// resolution returns a zero VersionAuthority that fails closed.
func ResolveVersionAuthority(ctx context.Context, eval RecordsReachEvaluator, tctx tools.ToolContext) VersionAuthority {
	if eval == nil {
		return VersionAuthority{}
	}
	ae, ok := eval.(RecordsApprovalEvaluator)
	if !ok {
		return VersionAuthority{}
	}
	rse, ok := eval.(ReadScopeEvaluator)
	if !ok {
		return VersionAuthority{}
	}
	visibleRoots := make(map[string]bool, len(tctx.Source.Roots))
	projectDir := ""
	for _, r := range tctx.Source.Roots {
		if !r.Outside && r.ID != "" {
			visibleRoots[r.ID] = true
			if r.Path != "" && (r.IsPrimary || projectDir == "") {
				projectDir = r.Path
			}
		}
	}
	isWorker := tctx.Source.SourceWorkspaceKind == api.SourceWorkspaceKindWorker || tctx.Source.WorkerBranchRoot != ""
	top := recordrelations.Topology{
		SessionID:    tctx.Identity.SessionID,
		IsWorker:     isWorker,
		VisibleRoots: visibleRoots,
	}
	denied, asked, rulesOK := ae.RecordsApprovalOverrides(ctx, tctx.Identity.ProjectID, projectDir, tctx.Identity.SessionID, tctx.ProfileID())
	if !rulesOK {
		return VersionAuthority{}
	}
	reach, ok := eval.RecordsReach(ctx, tctx.Identity.SessionID, tctx.ProfileID(), denied, asked, top)
	if !ok {
		return VersionAuthority{}
	}
	return VersionAuthority{
		Reach:           &reach,
		AssertReadScope: rse.AssertReadScope,
	}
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
// Authority rules (fail-closed):
//   - Positive SD04 authority (non-nil auth.Reach) is REQUIRED; missing evaluator
//     or failed profile resolution fails closed with COMMAND_RECORDS_NOT_AVAILABLE.
//   - If Reach.CanReadObject(source_changes, true) denies or RootKind needs approval,
//     returns COMMAND_RECORDS_NOT_AVAILABLE.
//   - The root must be positively present in BOTH tctx.Source.Roots and
//     auth.Reach.Topology.VisibleRoots (an explicit empty set withholds all roots).
//   - When auth.AssertReadScope is present, the path inside the visible root must
//     pass read-scope admission (denied paths inside a visible root are withheld).
//   - Explicit version_id lookups prove actual branch lineage through the source owner.
//   - Unretained or withheld versions create no file and return *VersionNotRetainedError.
func MaterializeVersionFile(
	ctx context.Context,
	tctx tools.ToolContext,
	auth VersionAuthority,
	outputDir string,
	outputRel string,
) (string, VersionMeta, error) {
	ref, ok := ParseVersionPath(outputRel)
	if !ok {
		return "", VersionMeta{}, os.ErrNotExist
	}
	if auth.Reach == nil || auth.AssertReadScope == nil {
		reader := "person"
		if tctx.Source.SourceWorkspaceKind == api.SourceWorkspaceKindWorker || tctx.Source.WorkerBranchRoot != "" {
			reader = "coordinator"
		}
		return "", VersionMeta{}, &toolrejection.ToolReject{
			Code: "COMMAND_RECORDS_NOT_AVAILABLE",
			Data: map[string]any{
				"path":           ref.Display,
				"records_kind":   string(recordrelations.RootKind),
				"records_reader": reader,
			},
		}
	}
	if allowed, _ := auth.Reach.CanReadObject(string(recordrelations.SourceChanges), true); !allowed || auth.Reach.NeedsApproval(recordrelations.RootKind) {
		return "", VersionMeta{}, &toolrejection.ToolReject{
			Code: "COMMAND_RECORDS_NOT_AVAILABLE",
			Data: map[string]any{
				"path":           ref.Display,
				"records_kind":   string(recordrelations.RootKind),
				"records_reader": auth.Reach.ReaderRole(),
			},
		}
	}
	root, visible := findVisibleRootByLabel(tctx.Source.Roots, ref.Label)
	if !visible {
		// Hidden or unknown root: no file, no error revealing it.
		return "", VersionMeta{}, os.ErrNotExist
	}
	// Require positive membership in VisibleRoots (never bypass on empty map).
	if !auth.Reach.Topology.VisibleRoots[root.ID] {
		return "", VersionMeta{}, os.ErrNotExist
	}
	// Enforce path read-scope inside the visible root (denylist / ignore / scope).
	// Missing root directory or read-scope denial fails closed.
	if root.Path == "" {
		return "", VersionMeta{}, os.ErrNotExist
	}
	if err := auth.AssertReadScope(ctx, root.Path, ref.RelPath, tctx.ProfileID()); err != nil {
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
	visibleOnBranch, err := checkBranchLineage(
		ctx, ledger.Files, tctx.Identity.ProjectID, branch, root.ID, ref.RelPath, ver,
		tctx.Source.WorkerBaselinePath, tctx.Source.WorkerBranchRoot, tctx.Source.Roots,
	)
	if err != nil {
		return "", VersionMeta{}, err
	}
	if !visibleOnBranch || ver.State != "content" {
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

func checkBranchLineage(
	ctx context.Context,
	files tools.SourceFileHistory,
	projectID string,
	branch sourcebranch.ID,
	rootID, relPath string,
	ver sourceledger.RestorableVersion,
	baselinePath, branchRoot string,
	roots []projectroot.RootRef,
) (bool, error) {
	if ver.RootID != rootID || ver.Path != relPath {
		return false, nil
	}
	lineage, ok := files.(VersionBranchVisibilityReader)
	if !ok {
		// Fail closed when the source owner cannot prove branch lineage.
		return ver.BranchID == branch, nil
	}
	return lineage.IsVersionVisibleOnBranch(ctx, projectID, branch, rootID, relPath, ver.ID, baselinePath, branchRoot, roots)
}

// checkConfinedReadOnlyVersion verifies that outputRel inside cleanOutput is a
// confined regular file (never a symlink), strictly read-only (no write bits),
// and matches expectedSHA.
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

// StageExternalVersionArgs materializes ONLY the @output/versions/ paths
// explicitly named in an installed program's expanded arguments into a fresh
// per-launch read-only directory, rewriting those arguments to the staged files.
// Cleanup delegates to fseffect.RemoveTreeGuarded pinned to the originally
// created directory identity so swapping or symlinking the staging entry can
// never alter or delete unrelated files or directories.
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
	var stageIdentity string
	var rewritten []string
	var auth VersionAuthority
	authResolved := false

	cleanupStage := func() {
		if stageDir == "" || stageIdentity == "" {
			return
		}
		_ = fseffect.RemoveTreeGuarded(fseffect.Location{
			Root: cleanOutput,
			Rel:  filepath.Base(stageDir),
		}, stageIdentity)
	}

	for i := 1; i < len(argv); i++ {
		rel, ok := extractOutputVersionRel(cleanOutput, argv[i])
		if !ok {
			continue
		}
		if !authResolved {
			auth = ResolveVersionAuthority(ctx, eval, tctx)
			authResolved = true
		}
		if stageDir == "" {
			dir, err := os.MkdirTemp(cleanOutput, ".launch-versions-*")
			if err != nil {
				return nil, noop, fmt.Errorf("create launch version staging dir: %w", err)
			}
			id, err := fspath.EntryIdentity(dir)
			if err != nil {
				_ = os.Remove(dir)
				return nil, noop, fmt.Errorf("capture launch version staging dir identity: %w", err)
			}
			stageDir = dir
			stageIdentity = id
		}
		absStaged, _, err := MaterializeVersionFile(ctx, tctx, auth, stageDir, rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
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
			cleanupStage()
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
	return rewritten, cleanupStage, nil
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
