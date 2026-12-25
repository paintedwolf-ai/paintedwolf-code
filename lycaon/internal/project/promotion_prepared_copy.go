package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/workspace"
)

// removePreparedCopy removes StagePath only when the host can show it wrote
// everything inside it. Otherwise StagePath stays on disk and an error is
// returned so the promotion stops and LeftoverDraft names it.
func removePreparedCopy(ctx context.Context, promotion *Promotion) error {
	info, err := os.Lstat(promotion.StagePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect prepared workspace: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	if promotion.ManifestSHA256 != "" {
		digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
		if err != nil {
			return fmt.Errorf("hash prepared workspace: %w", err)
		}
		if digest != promotion.ManifestSHA256 {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
	} else if err := verifyQueuedPreparedCopy(ctx, promotion); err != nil {
		return err
	}
	if err := os.RemoveAll(promotion.StagePath); err != nil {
		return fmt.Errorf("remove prepared workspace: %w", err)
	}
	return nil
}

// verifyQueuedPreparedCopy confirms that a prepared copy left before staging
// recorded its manifest contains only entries copied from SourcePath (plus an
// initialized .git directory when InitGit is set and SourcePath has none).
func verifyQueuedPreparedCopy(ctx context.Context, promotion *Promotion) error {
	stageRoot, err := os.OpenRoot(promotion.StagePath)
	if err != nil {
		return fmt.Errorf("open prepared workspace: %w", err)
	}
	defer func() { _ = stageRoot.Close() }()
	sourceRoot, err := os.OpenRoot(promotion.SourcePath)
	if err != nil {
		return fmt.Errorf("open draft workspace: %w", err)
	}
	defer func() { _ = sourceRoot.Close() }()

	allowInitGit := false
	if promotion.InitGit {
		if _, err := sourceRoot.Lstat(".git"); errors.Is(err, os.ErrNotExist) {
			allowInitGit = true
		} else if err != nil {
			return fmt.Errorf("inspect draft git directory: %w", err)
		}
	}

	return sandbox.SurveyWalk(ctx, promotion.StagePath, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if allowInitGit && (entry.Rel == ".git" || strings.HasPrefix(entry.Rel, ".git/")) {
			if entry.Rel == ".git" && !entry.IsDir {
				return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
			}
			return sandbox.SurveyContinue, nil
		}
		rel := filepath.FromSlash(entry.Rel)
		stageInfo, err := entry.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyContinue, fmt.Errorf("inspect prepared entry %q: %w", entry.Rel, err)
		}
		sourceInfo, err := sourceRoot.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
		}
		if err != nil {
			return sandbox.SurveyContinue, fmt.Errorf("inspect draft entry %q: %w", entry.Rel, err)
		}
		if stageInfo.Mode().Type() != sourceInfo.Mode().Type() {
			return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
		}
		switch {
		case entry.IsDir:
			return sandbox.SurveyContinue, nil
		case stageInfo.Mode()&os.ModeSymlink != 0:
			stageTarget, err := stageRoot.Readlink(rel)
			if err != nil {
				return sandbox.SurveyContinue, fmt.Errorf("readlink prepared entry %q: %w", entry.Rel, err)
			}
			sourceTarget, err := sourceRoot.Readlink(rel)
			if err != nil {
				return sandbox.SurveyContinue, fmt.Errorf("readlink draft entry %q: %w", entry.Rel, err)
			}
			if stageTarget != sourceTarget {
				return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
			}
			return sandbox.SurveyContinue, nil
		case stageInfo.Mode().IsRegular():
			if stageInfo.Size() != sourceInfo.Size() {
				return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
			}
			same, err := sameRootFiles(stageRoot, sourceRoot, rel)
			if err != nil {
				return sandbox.SurveyContinue, fmt.Errorf("compare prepared entry %q: %w", entry.Rel, err)
			}
			if !same {
				return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
			}
			return sandbox.SurveyContinue, nil
		default:
			return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
		}
	})
}

func sameRootFiles(stageRoot, sourceRoot *os.Root, rel string) (bool, error) {
	stageFile, err := stageRoot.Open(rel)
	if err != nil {
		return false, err
	}
	defer func() { _ = stageFile.Close() }()
	sourceFile, err := sourceRoot.Open(rel)
	if err != nil {
		return false, err
	}
	defer func() { _ = sourceFile.Close() }()

	var stageBuf, sourceBuf [32 * 1024]byte
	for {
		nStage, errStage := io.ReadFull(stageFile, stageBuf[:])
		nSource, errSource := io.ReadFull(sourceFile, sourceBuf[:])
		if nStage != nSource || !bytes.Equal(stageBuf[:nStage], sourceBuf[:nSource]) {
			return false, nil
		}
		stageEOF := errors.Is(errStage, io.EOF) || errors.Is(errStage, io.ErrUnexpectedEOF)
		sourceEOF := errors.Is(errSource, io.EOF) || errors.Is(errSource, io.ErrUnexpectedEOF)
		if errStage != nil && !stageEOF {
			return false, errStage
		}
		if errSource != nil && !sourceEOF {
			return false, errSource
		}
		if stageEOF || sourceEOF {
			return stageEOF && sourceEOF, nil
		}
	}
}
