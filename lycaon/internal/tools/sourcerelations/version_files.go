package sourcerelations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
// file on first use as a read-only file verified by digest.
//
// Authority rules:
//   - If the root record kind is withheld, returns COMMAND_RECORDS_NOT_AVAILABLE.
//   - If <label> does not match a visible root (including hidden roots), creates no
//     file and returns os.ErrNotExist without revealing the hidden root.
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
	if ver.State != "content" || (ver.RootID != "" && ver.RootID != root.ID) || (ver.Path != "" && ver.Path != ref.RelPath) {
		return "", VersionMeta{}, &VersionNotRetainedError{
			VersionPath: ref.Display, SourcePath: ref.RelPath, Version: ref.Version, RootLabel: ref.Label,
		}
	}
	sum := sha256.Sum256(ver.Content)
	gotSHA := hex.EncodeToString(sum[:])
	if ver.SHA256 != "" && !strings.EqualFold(gotSHA, ver.SHA256) {
		return "", VersionMeta{}, fmt.Errorf("version %s digest mismatch: got %s want %s", ver.ID, gotSHA, ver.SHA256)
	}

	absTarget := filepath.Join(filepath.Clean(outputDir), filepath.FromSlash(outputRel))
	if existing, err := os.ReadFile(absTarget); err == nil { // #nosec G304 -- bounded under session output dir
		esum := sha256.Sum256(existing)
		if hex.EncodeToString(esum[:]) == gotSHA {
			return absTarget, VersionMeta{
				RootID: root.ID, Label: ref.Label, RelPath: ref.RelPath,
				VersionID: ver.ID, Selector: ref.Version, SHA256: gotSHA,
			}, nil
		}
	}
	res, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: filepath.Clean(outputDir), Rel: filepath.FromSlash(outputRel)},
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
	return absTarget, VersionMeta{
		RootID: root.ID, Label: ref.Label, RelPath: ref.RelPath,
		VersionID: ver.ID, Selector: ref.Version, SHA256: gotSHA,
	}, nil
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
