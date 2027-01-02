package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// RestoreVersionTool restores a file to a retained source version.
type RestoreVersionTool struct {
	Boundary     *sandbox.Boundary
	ContentApply ContentApplyGate
}

type restoreVersionLedger interface {
	ResolveHead(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (sourceledger.BranchHead, error)
	ResolveDeletedPath(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (sourceledger.DeletedPath, error)
	ReadRestorableVersion(ctx context.Context, projectID, versionID string) (sourceledger.RestorableVersion, error)
	QueryFileVersions(ctx context.Context, projectID, fileID string, limit int, beforeOrdinal int64) (sourceledger.FileVersionsResult, error)
}

func restoreBranch(tctx tools.ToolContext, rootID string) sourcebranch.ID {
	if branch, err := tctx.SourceBranch(rootID); err == nil && branch != "" {
		return branch
	}
	return sourcebranch.Trunk
}

func (t *RestoreVersionTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	path, _ := args["path"].(string)
	versionID, _ := args["version_id"].(string)
	baseVersionID, _ := args["base_version_id"].(string)

	path = strings.TrimSpace(path)
	versionID = strings.TrimSpace(versionID)
	baseVersionID = strings.TrimSpace(baseVersionID)

	if path == "" {
		return "", toolkit.MissingArg("path")
	}

	if err := assertProfileWriteScope(ctx, t.Boundary, tctx, path, "restore_version"); err != nil {
		return "", writeScopeReject(ctx, t.Boundary, tctx, path, tctx.ProfileID(), "restore_version", err)
	}

	resolved, err := projectpaths.ResolveWrite(ctx, t.Boundary, tctx, path)
	if err != nil {
		return "", err
	}
	path = resolved.DisplayPath

	ledger := tctx.Source.History.Files
	if ledger == nil {
		return "", &toolrejection.ToolReject{
			Code: policycode.SourceVersionUnavailable,
			Data: map[string]any{
				"path":   path,
				"detail": "the source ledger is not configured for this session",
			},
		}
	}

	rootID := resolved.Root.ID
	rel := resolved.ScopeRel
	branch := restoreBranch(tctx, rootID)

	targetVer, targetVersionID, err := resolveRestorableVersion(
		ctx, ledger, tctx.Identity.ProjectID, branch, rootID, rel, path, versionID, baseVersionID,
	)
	if err != nil {
		if reject := toolrejection.AsToolReject(err); reject != nil {
			reject.History = &toolrejection.RecordedFile{RootID: rootID, Path: rel}
		}
		return "", err
	}

	if targetVer.State == api.SourceVersionStateAbsent {
		return restoreAbsentVersion(ctx, tctx, resolved, targetVersionID)
	}

	targetContent, err := targetVer.Text()
	if err != nil {
		return "", &toolrejection.ToolReject{
			Code: policycode.SourceVersionUnavailable,
			Data: map[string]any{
				"path":           path,
				"version_id":     targetVersionID,
				"version_binary": errors.Is(err, textfile.ErrBinary),
				"detail":         fmt.Sprintf("exact content for version %s is unavailable", targetVersionID),
			},
		}
	}
	review, err := prepareContentReview(ctx, t.ContentApply, "restore_version", resolved, tctx)
	if err != nil {
		return "", err
	}
	return t.restoreContent(ctx, tctx, resolved, targetContent, targetVersionID, review)
}

func resolveRestorableVersion(
	ctx context.Context,
	ledger restoreVersionLedger,
	projectID string,
	branch sourcebranch.ID,
	rootID, rel, path string,
	versionID, baseVersionID string,
) (sourceledger.RestorableVersion, string, error) {
	head, err := ledger.ResolveHead(ctx, projectID, branch, rootID, rel)
	if errors.Is(err, sourceledger.ErrHistoryNotFound) {
		// A deleted file keeps its history under the deletion's head.
		deleted, deletedErr := ledger.ResolveDeletedPath(ctx, projectID, branch, rootID, rel)
		if deletedErr == nil {
			head, err = sourceledger.BranchHead{FileID: deleted.FileID, VersionID: deleted.VersionID, RootID: rootID, Path: rel, State: api.SourceVersionStateAbsent}, nil
		} else if !errors.Is(deletedErr, sourceledger.ErrHistoryNotFound) {
			err = deletedErr
		}
	}
	if err != nil && !errors.Is(err, sourceledger.ErrHistoryNotFound) {
		return sourceledger.RestorableVersion{}, "", fmt.Errorf("resolve file head: %w", err)
	}

	targetVersionID := versionID
	if targetVersionID == "" {
		if errors.Is(err, sourceledger.ErrHistoryNotFound) || head.FileID == "" {
			return sourceledger.RestorableVersion{}, "", &toolrejection.ToolReject{
				Code: policycode.SourceVersionNotFound,
				Data: map[string]any{
					"path":   path,
					"detail": fmt.Sprintf("no recorded history for %s", path),
				},
			}
		}
		versionsResult, qErr := ledger.QueryFileVersions(ctx, projectID, head.FileID, 2, 0)
		if qErr != nil {
			return sourceledger.RestorableVersion{}, "", fmt.Errorf("query file versions: %w", qErr)
		}
		if len(versionsResult.Versions) < 2 {
			return sourceledger.RestorableVersion{}, "", &toolrejection.ToolReject{
				Code: policycode.SourceVersionNoPredecessor,
				Data: map[string]any{
					"path":   path,
					"detail": fmt.Sprintf("file %s has only one recorded version (%s)", path, head.VersionID),
				},
			}
		}
		targetVersionID = versionsResult.Versions[1].ID
	}

	if baseVersionID != "" {
		curr := head.VersionID
		if errors.Is(err, sourceledger.ErrHistoryNotFound) {
			curr = "untracked"
		}
		if curr != baseVersionID {
			return sourceledger.RestorableVersion{}, "", &toolrejection.ToolReject{
				Code: policycode.SourceVersionBaseMismatch,
				Data: map[string]any{
					"path":     path,
					"expected": baseVersionID,
					"current":  curr,
					"detail":   fmt.Sprintf("current version %s does not match expected base_version_id %s", curr, baseVersionID),
				},
			}
		}
	}

	targetVer, err := ledger.ReadRestorableVersion(ctx, projectID, targetVersionID)
	if err != nil {
		if errors.Is(err, sourceledger.ErrHistoryNotFound) {
			return sourceledger.RestorableVersion{}, "", &toolrejection.ToolReject{
				Code: policycode.SourceVersionNotFound,
				Data: map[string]any{
					"path":       path,
					"version_id": targetVersionID,
					"detail":     fmt.Sprintf("version %s was not found", targetVersionID),
				},
			}
		}
		if errors.Is(err, sourceledger.ErrVersionUnavailable) {
			return sourceledger.RestorableVersion{}, "", &toolrejection.ToolReject{
				Code: policycode.SourceVersionUnavailable,
				Data: map[string]any{
					"path":       path,
					"version_id": targetVersionID,
					"detail":     fmt.Sprintf("exact content for version %s is unavailable", targetVersionID),
				},
			}
		}
		return sourceledger.RestorableVersion{}, "", fmt.Errorf("read target version %s: %w", targetVersionID, err)
	}

	if head.FileID != "" && targetVer.FileID != "" && targetVer.FileID != head.FileID {
		return sourceledger.RestorableVersion{}, "", &toolrejection.ToolReject{
			Code: policycode.SourceVersionPathMismatch,
			Data: map[string]any{
				"path":       path,
				"version_id": targetVersionID,
				"detail":     fmt.Sprintf("version %s belongs to a different file", targetVersionID),
			},
		}
	}

	return targetVer, targetVersionID, nil
}

func restoreAbsentVersion(
	ctx context.Context,
	tctx tools.ToolContext,
	resolved projectpaths.Resolved,
	targetVersionID string,
) (string, error) {
	path := resolved.DisplayPath
	var (
		before    *string
		beforeSHA string
	)
	st, err := loadReplacedText(ctx, "restore_version", tctx, resolved)
	if err == nil {
		beforeText := st.Content
		before = &beforeText
		beforeSHA = st.SHA256()
	} else if os.IsNotExist(err) {
		return fmt.Sprintf("File %s is already absent (matches version %s)", path, targetVersionID), nil
	} else if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code == policycode.ReadBinaryDenied {
		f, readErr := resolved.OpenForHost()
		if os.IsNotExist(readErr) {
			return fmt.Sprintf("File %s is already absent (matches version %s)", path, targetVersionID), nil
		}
		if readErr != nil {
			return "", fmt.Errorf("read failed: %w", readErr)
		}
		raw, readErr := io.ReadAll(f)
		_ = f.Close()
		if readErr != nil {
			return "", fmt.Errorf("read failed: %w", readErr)
		}
		beforeSHA = textfile.SHA256(raw)
	} else {
		return "", fmt.Errorf("read failed: %w", err)
	}

	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return "", err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return "", err
	}
	target := resolvedMutationTarget(resolved)
	checked, err := checkTaken(ctx, tctx, memory, taking{removes: true, savesDrafts: true}, target)
	if err != nil {
		return "", err
	}
	if err := removeAgentPath(ctx, tctx, checked, target, fseffect.RemoveFile, beforeSHA, memory, nil); err != nil {
		return "", fmt.Errorf("restore absent state for %s: %w", path, err)
	}
	checked.Report(ctx, tctx)
	captureFileEdit(tctx, resolved, textEdit{before: before, deleted: true})
	afterSuccessfulMutationResolved(ctx, tctx, resolved)
	return fmt.Sprintf("Restored %s to absent state (removed file to match version %s)", path, targetVersionID), nil
}

func (t *RestoreVersionTool) restoreContent(
	ctx context.Context,
	tctx tools.ToolContext,
	resolved projectpaths.Resolved,
	targetContent string,
	targetVersionID string,
	review ContentReview,
) (string, error) {
	path := resolved.DisplayPath
	return retryEditorOperation(ctx, path, func() (string, error) {
		var before *string
		st, err := loadReplacedText(ctx, "restore_version", tctx, resolved)
		if err == nil {
			beforeText := st.Content
			before = &beforeText
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("read failed: %w", err)
		}

		checked, err := checkReplacedText(ctx, tctx, resolved, st, before != nil)
		if err != nil {
			return "", err
		}

		finalContent := targetContent
		reportTextIntent(tctx, resolved, st, before != nil, finalContent)
		if review != nil {
			var err error
			finalContent, err = review.ApproveText(ctx, before, targetContent, tctx)
			if err != nil {
				return "", err
			}
			if finalContent != targetContent {
				reportTextIntent(tctx, resolved, st, before != nil, finalContent)
			}
		}

		landed, err := landEditedText(ctx, tctx, checked, "restore_version", resolved, st, editorTextProposal{Authored: targetContent, Reviewed: finalContent, Replaces: true})
		if err != nil {
			return "", err
		}
		checked.Report(ctx, tctx)
		captureFileEdit(tctx, resolved, textEdit{before: before, after: finalContent})
		tctx.WroteText(ctx, resolved.Abs, syntaxhealth.BeforeText(before), finalContent)
		afterSuccessfulMutationResolved(ctx, tctx, resolved)
		receipt := fmt.Sprintf("Restored %s to version %s (%d bytes)", path, targetVersionID, len(finalContent))
		if note := landed.note(); note != "" {
			receipt += "\n" + note
		}
		return receipt, nil
	})
}
