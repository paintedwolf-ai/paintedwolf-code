package sourcerelations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/pkg/api"
)

// AccessBoundary decides record reach for a profile and path reads inside a
// visible root. *sandbox.Boundary implements it.
type AccessBoundary interface {
	recordaccess.Profiles
	AssertReadScope(ctx context.Context, projectDir, relPath, profileID string) error
}

// VersionAuthority carries the reach and read rules required to materialize a
// version file. A zero/nil Reach or nil AssertReadScope fails closed and withholds bytes.
type VersionAuthority struct {
	Reach           *recordrelations.Reach
	AssertReadScope func(ctx context.Context, rootDir, relPath, profileID string) error
}

// ResolveVersionAuthority takes the invocation's records decision and the
// boundary's read scope. Without either, the zero value withholds every file.
func ResolveVersionAuthority(ctx context.Context, boundary AccessBoundary, tctx tools.ToolContext) VersionAuthority {
	if boundary == nil {
		return VersionAuthority{}
	}
	reach, err := recordaccess.Reach(ctx, tctx, boundary)
	if err != nil {
		return VersionAuthority{}
	}
	return VersionAuthority{Reach: &reach, AssertReadScope: boundary.AssertReadScope}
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

// VersionNotRetainedError reports that a requested version file has no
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

// Is reports the version's file as absent.
func (e *VersionNotRetainedError) Is(target error) bool { return target == fs.ErrNotExist }

// Report tells the caller of tctx's call, whose program sees a missing file.
func (e *VersionNotRetainedError) Report(tctx tools.ToolContext) {
	tctx.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		o.Facts = o.Facts.WithLostVersion(&guidance.LostVersion{Path: e.SourcePath, VersionPath: e.VersionPath})
	})
}

// ToolReject builds the structured READ_PATH_NOT_FOUND rejection carrying the
// version_not_retained fact for host utilities.
func (e *VersionNotRetainedError) ToolReject(tool string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code: policycode.ReadPathNotFound,
		Data: map[string]any{
			"tool":                 tool,
			"path":                 e.SourcePath,
			"version_path":         e.VersionPath,
			"version_not_retained": true,
		},
	}
}

// MaterializeVersionFile resolves and writes a versions/<version>/<label>/<path>
// file on first use as a confined, regular, read-only file verified by digest.
//
// Authority rules (fail-closed):
//   - A nil auth.Reach or a failed profile resolution fails closed with COMMAND_RECORDS_NOT_AVAILABLE.
//   - If Reach.CanReadObject(source_changes, true) denies or RootKind needs approval,
//     returns COMMAND_RECORDS_NOT_AVAILABLE.
//   - The root must be positively present in BOTH tctx.Source.Roots and
//     auth.Reach.Topology.VisibleRoots (an explicit empty set withholds all roots).
//   - The path inside the visible root must pass auth.AssertReadScope; its refusal is returned.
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
	display := VersionPath(tctx.Host.SessionOutputDir, ref.Version, ref.Label, ref.RelPath)
	if auth.Reach == nil || auth.AssertReadScope == nil {
		reach := auth.Reach
		if reach == nil {
			reach = &recordrelations.Reach{Topology: recordaccess.Topology(tctx)}
		}
		return "", VersionMeta{}, &toolrejection.ToolReject{
			Code: policycode.CommandRecordsNotAvailable,
			Data: map[string]any{
				"path":           display,
				"records_kind":   string(recordrelations.RootKind),
				"records_reader": reach.ReaderRole(),
			},
		}
	}
	allowed, _ := auth.Reach.CanReadObject(string(recordrelations.SourceChanges), true)
	needsApproval := auth.Reach.NeedsApproval(recordrelations.RootKind)
	if !allowed || needsApproval {
		return "", VersionMeta{}, &toolrejection.ToolReject{
			Code: policycode.CommandRecordsNotAvailable,
			Data: map[string]any{
				"path":                      display,
				"records_kind":              string(recordrelations.RootKind),
				"records_reader":            auth.Reach.ReaderRole(),
				"records_approval_required": allowed && needsApproval,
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
	// The source file's own read rules decide, and their refusal is the answer.
	if root.Path == "" {
		return "", VersionMeta{}, os.ErrNotExist
	}
	if err := auth.AssertReadScope(ctx, root.Path, ref.RelPath, tctx.ProfileID()); err != nil {
		return "", VersionMeta{}, errors.Join(err, &toolrejection.ToolReject{
			Code: policycode.SurveyPathEscape, Data: map[string]any{"path": ref.RelPath, "reason": err.Error()},
		})
	}

	ledger := tctx.Source.History
	if ledger.Files == nil {
		return "", VersionMeta{}, &VersionNotRetainedError{
			VersionPath: display, SourcePath: ref.RelPath, Version: ref.Version, RootLabel: ref.Label,
		}
	}
	branch, err := tctx.SourceBranch(root.ID)
	if err != nil {
		return "", VersionMeta{}, err
	}
	viewLedger, closeView, err := ledger.OpenReadView(ctx)
	if err != nil {
		return "", VersionMeta{}, err
	}
	defer func() { _ = closeView() }()
	ver, err := resolveVersionForFile(ctx, tctx, viewLedger, root.ID, branch, ref)
	if err != nil {
		if isHistoryMissing(err) {
			return "", VersionMeta{}, &VersionNotRetainedError{
				VersionPath: display, SourcePath: ref.RelPath, Version: ref.Version, RootLabel: ref.Label,
			}
		}
		return "", VersionMeta{}, err
	}
	visibleOnBranch, err := checkBranchLineage(
		ctx, viewLedger.Files, tctx.Identity.ProjectID, branch, root.ID, ref.RelPath, ver,
		tctx.Source.WorkerBaselinePath, tctx.Source.WorkerBranchRoot, tctx.Source.Roots,
	)
	closeErr := closeView()
	if err != nil {
		return "", VersionMeta{}, err
	}
	if closeErr != nil {
		return "", VersionMeta{}, closeErr
	}
	if !visibleOnBranch || ver.State != api.SourceVersionStateContent {
		return "", VersionMeta{}, &VersionNotRetainedError{
			VersionPath: display, SourcePath: ref.RelPath, Version: ref.Version, RootLabel: ref.Label,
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
		return "", VersionMeta{}, fmt.Errorf("materialize version file %s: %w", display, err)
	}
	if res.SHA256 != "" && !strings.EqualFold(res.SHA256, gotSHA) {
		return "", VersionMeta{}, fmt.Errorf("materialized version file %s digest mismatch", display)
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
	return files.IsVersionVisibleOnBranch(ctx, projectID, branch, rootID, relPath, ver.ID, baselinePath, branchRoot, roots)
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

// StageExternalVersionArgs materializes ONLY the version files
// explicitly named in an installed program's expanded arguments into a fresh
// per-launch read-only directory, rewriting those arguments to the staged files.
// Cleanup delegates to fseffect.RemoveTreeGuarded pinned to the originally
// created directory identity so swapping or symlinking the staging entry can
// never alter or delete unrelated files or directories.
func StageExternalVersionArgs(
	ctx context.Context,
	boundary AccessBoundary,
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

	ensureStageDir := func() error {
		if stageDir != "" {
			return nil
		}
		dir, err := os.MkdirTemp(cleanOutput, ".launch-versions-*")
		if err != nil {
			return fmt.Errorf("create launch version staging dir: %w", err)
		}
		id, err := fspath.EntryIdentity(dir)
		if err != nil {
			_ = os.Remove(dir)
			return fmt.Errorf("capture launch version staging dir identity: %w", err)
		}
		stageDir = dir
		stageIdentity = id
		return nil
	}

	for i := 1; i < len(argv); i++ {
		rel, ok := StoredVersionRel(outputDir, argv[i])
		if !ok {
			continue
		}
		ref, cleanRel, kind := ClassifyVersionPath(rel)
		if kind == VersionPathOutside {
			continue
		}
		if err := ensureStageDir(); err != nil {
			return nil, noop, err
		}
		if kind == VersionPathReserved {
			if rewritten == nil {
				rewritten = append([]string(nil), argv...)
			}
			rewritten[i] = filepath.Join(stageDir, ".reserved", filepath.FromSlash(cleanRel))
			continue
		}
		canonicalRel := ref.OutputRel()
		if !authResolved {
			auth = ResolveVersionAuthority(ctx, boundary, tctx)
			authResolved = true
		}
		absStaged, _, err := MaterializeVersionFile(ctx, tctx, auth, stageDir, canonicalRel)
		if err != nil {
			if lost, ok := IsVersionNotRetained(err); ok {
				err = lost.ToolReject(filepath.Base(argv[0]))
			} else if errors.Is(err, os.ErrNotExist) {
				if rewritten == nil {
					rewritten = append([]string(nil), argv...)
				}
				rewritten[i] = filepath.Join(stageDir, filepath.FromSlash(canonicalRel))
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

// VersionSource names the source file whose version is at abs.
func VersionSource(tctx tools.ToolContext, abs string) (root projectroot.RootRef, relPath string, ok bool) {
	rel, stored := StoredVersionRel(tctx.Host.SessionOutputDir, abs)
	if !stored {
		return projectroot.RootRef{}, "", false
	}
	ref, ok := ParseVersionPath(rel)
	if !ok {
		return projectroot.RootRef{}, "", false
	}
	root, ok = findVisibleRootByLabel(tctx.Source.Roots, ref.Label)
	return root, ref.RelPath, ok
}

// findVisibleRootByLabel finds the root a version path names, spelled as
// rootBinder.label spells it: by label, or by id for a root without one.
func findVisibleRootByLabel(roots []projectroot.RootRef, label string) (projectroot.RootRef, bool) {
	unlabeled := projectroot.RootRef{}
	for _, r := range roots {
		if r.Outside || r.ID == "" {
			continue
		}
		own := strings.TrimSpace(r.Label)
		if own != "" && strings.EqualFold(own, label) {
			return r, true
		}
		if own == "" && r.ID == label {
			unlabeled = r
		}
	}
	return unlabeled, unlabeled.ID != ""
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
		baseline, err := sessionBaselineVersion(ctx, ledger.Files, tctx.Identity.ProjectID, branch, rootID, ref.RelPath, floor)
		if err != nil {
			return sourceledger.RestorableVersion{}, err
		}
		versionID = baseline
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
