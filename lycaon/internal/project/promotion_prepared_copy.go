package project

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/workspace"
)

const stageRecordFilename = "promotion-stage.json"

// stageRecord is the host's own durable record of what it wrote into StagePath
// while the promotion is still queued (before ManifestSHA256 is recorded). It
// lives under the project's host data directory, outside agent confinement.
type stageRecord struct {
	StagePath     string                      `json:"stage_path"`
	StageID       string                      `json:"stage_id"`
	Entries       map[string]stageEntryRecord `json:"entries"`
	ActiveFile    *stageActiveFile            `json:"active_file,omitempty"`
	GitInitActive bool                        `json:"git_init_active,omitempty"`
}

type stageEntryRecord struct {
	Kind   string `json:"kind"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Target string `json:"target,omitempty"`
}

type stageActiveFile struct {
	Rel      string `json:"rel"`
	Identity string `json:"identity"`
	MaxSize  int64  `json:"max_size"`
}

func stageRecordPath(promotion *Promotion) string {
	dataDir := filepath.Dir(filepath.Dir(promotion.SourcePath))
	dir := HostDataDir(dataDir, promotion.ProjectID)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, stageRecordFilename)
}

func saveStageRecord(promotion *Promotion, rec *stageRecord) error {
	dataDir := filepath.Dir(filepath.Dir(promotion.SourcePath))
	dir, err := EnsureHostDataDir(dataDir, promotion.ProjectID)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, stageRecordFilename)
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

func loadStageRecord(promotion *Promotion) (*stageRecord, error) {
	path := stageRecordPath(promotion)
	if path == "" {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec stageRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if rec.Entries == nil {
		rec.Entries = map[string]stageEntryRecord{}
	}
	return &rec, nil
}

func clearStageRecord(promotion *Promotion) {
	if path := stageRecordPath(promotion); path != "" {
		_ = os.Remove(path)
	}
}

func newStageRecorder(promotion *Promotion, afterChunk func(rel string, written int64) error) (*stageRecord, *workspace.CopyTreeRecorder) {
	state := &stageRecord{
		StagePath: filepath.Clean(promotion.StagePath),
		Entries:   map[string]stageEntryRecord{},
	}
	rec := &workspace.CopyTreeRecorder{
		OnRootCreated: func(stageID string) error {
			state.StageID = stageID
			return saveStageRecord(promotion, state)
		},
		OnDir: func(rel string) error {
			state.Entries[rel] = stageEntryRecord{Kind: "dir"}
			return saveStageRecord(promotion, state)
		},
		OnSymlink: func(rel, target string) error {
			state.Entries[rel] = stageEntryRecord{Kind: "symlink", Target: target}
			return saveStageRecord(promotion, state)
		},
		OnFileStart: func(rel, fileID string, sourceSize int64) error {
			state.ActiveFile = &stageActiveFile{Rel: rel, Identity: fileID, MaxSize: sourceSize}
			return saveStageRecord(promotion, state)
		},
		AfterChunk: afterChunk,
		OnFileDone: func(rel, sha256Hex string, size int64) error {
			state.Entries[rel] = stageEntryRecord{Kind: "file", SHA256: sha256Hex, Size: size}
			state.ActiveFile = nil
			return saveStageRecord(promotion, state)
		},
	}
	return state, rec
}

func recordStageGitInitStart(promotion *Promotion, state *stageRecord) error {
	state.GitInitActive = true
	return saveStageRecord(promotion, state)
}

// recordStageGitInitDone records every entry git init created under
// StagePath/.git and clears GitInitActive, even when git init returned an error.
func recordStageGitInitDone(ctx context.Context, promotion *Promotion, state *stageRecord) error {
	gitDir := filepath.Join(promotion.StagePath, ".git")
	info, err := os.Lstat(gitDir)
	if err == nil && info.IsDir() {
		state.Entries[".git"] = stageEntryRecord{Kind: "dir"}
		stageRoot, openErr := os.OpenRoot(promotion.StagePath)
		if openErr != nil {
			return openErr
		}
		defer func() { _ = stageRoot.Close() }()
		walkErr := sandbox.SurveyWalk(ctx, gitDir, sandbox.SurveyOptions{
			IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
		}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
			rel := ".git/" + entry.Rel
			entryInfo, infoErr := entry.DirEntry.Info()
			if infoErr != nil {
				return sandbox.SurveyContinue, infoErr
			}
			rec, recErr := snapshotStageEntry(stageRoot, rel, entryInfo)
			if recErr != nil {
				return sandbox.SurveyContinue, recErr
			}
			state.Entries[rel] = rec
			return sandbox.SurveyContinue, nil
		})
		if walkErr != nil {
			return walkErr
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	state.GitInitActive = false
	return saveStageRecord(promotion, state)
}

func snapshotStageEntry(root *os.Root, slashRel string, info os.FileInfo) (stageEntryRecord, error) {
	rel := filepath.FromSlash(slashRel)
	switch {
	case info.IsDir():
		return stageEntryRecord{Kind: "dir"}, nil
	case info.Mode()&os.ModeSymlink != 0:
		target, err := root.Readlink(rel)
		if err != nil {
			return stageEntryRecord{}, err
		}
		return stageEntryRecord{Kind: "symlink", Target: target}, nil
	case info.Mode().IsRegular():
		sum, size, err := hashRootFile(root, rel)
		if err != nil {
			return stageEntryRecord{}, err
		}
		return stageEntryRecord{Kind: "file", SHA256: sum, Size: size}, nil
	default:
		return stageEntryRecord{}, fmt.Errorf("unsupported git entry %q", slashRel)
	}
}

func hashRootFile(root *os.Root, rel string) (string, int64, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// removePreparedCopy removes StagePath only when the host can show it wrote
// everything inside it. Otherwise StagePath stays on disk and an error is
// returned so the promotion stops and LeftoverDraft names it.
func removePreparedCopy(ctx context.Context, promotion *Promotion) error {
	if _, err := os.Lstat(promotion.StagePath); errors.Is(err, os.ErrNotExist) {
		clearStageRecord(promotion)
		return nil
	}
	if err := verifyPreparedCopy(ctx, promotion); err != nil {
		return err
	}
	if err := os.RemoveAll(promotion.StagePath); err != nil {
		return fmt.Errorf("remove prepared workspace: %w", err)
	}
	clearStageRecord(promotion)
	return nil
}

// verifyPreparedCopy reports nil only when StagePath does not exist or every
// entry inside StagePath is proven to have been written by the host.
func verifyPreparedCopy(ctx context.Context, promotion *Promotion) error {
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
		return nil
	}
	return verifyQueuedPreparedCopy(ctx, promotion)
}

// verifyQueuedPreparedCopy checks StagePath against the host's own durable
// stage record rather than the mutable draft workspace.
func verifyQueuedPreparedCopy(ctx context.Context, promotion *Promotion) error {
	rec, err := loadStageRecord(promotion)
	if err != nil {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	if filepath.Clean(rec.StagePath) != filepath.Clean(promotion.StagePath) {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	liveStageID, err := fspath.EntryIdentity(promotion.StagePath)
	if err != nil || !fspath.SameEntryAcrossRestart(rec.StageID, liveStageID) {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	stageRoot, err := os.OpenRoot(promotion.StagePath)
	if err != nil {
		return fmt.Errorf("open prepared workspace: %w", err)
	}
	defer func() { _ = stageRoot.Close() }()

	return sandbox.SurveyWalk(ctx, promotion.StagePath, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if rec.GitInitActive && (entry.Rel == ".git" || strings.HasPrefix(entry.Rel, ".git/")) {
			if entry.Rel == ".git" && !entry.IsDir {
				return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
			}
			return sandbox.SurveyContinue, nil
		}
		stageInfo, err := entry.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyContinue, fmt.Errorf("inspect prepared entry %q: %w", entry.Rel, err)
		}
		rel := filepath.FromSlash(entry.Rel)
		if rec.ActiveFile != nil && entry.Rel == rec.ActiveFile.Rel {
			if !stageInfo.Mode().IsRegular() || stageInfo.Size() > rec.ActiveFile.MaxSize {
				return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
			}
			liveID, idErr := fspath.EntryIdentity(filepath.Join(promotion.StagePath, rel))
			if idErr != nil || !fspath.SameEntryAcrossRestart(rec.ActiveFile.Identity, liveID) {
				return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
			}
			return sandbox.SurveyContinue, nil
		}
		want, ok := rec.Entries[entry.Rel]
		if !ok {
			return sandbox.SurveyContinue, fmt.Errorf("prepared workspace changed; it was preserved")
		}
		return sandbox.SurveyContinue, matchRecordedStageEntry(stageRoot, rel, stageInfo, want)
	})
}

func matchRecordedStageEntry(stageRoot *os.Root, rel string, info os.FileInfo, want stageEntryRecord) error {
	switch want.Kind {
	case "dir":
		if !info.IsDir() {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
		return nil
	case "symlink":
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
		target, err := stageRoot.Readlink(rel)
		if err != nil {
			return fmt.Errorf("readlink prepared entry %q: %w", rel, err)
		}
		if target != want.Target {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
		return nil
	case "file":
		if !info.Mode().IsRegular() || info.Size() != want.Size {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
		sum, size, err := hashRootFile(stageRoot, rel)
		if err != nil {
			return fmt.Errorf("hash prepared entry %q: %w", rel, err)
		}
		if size != want.Size || sum != want.SHA256 {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
		return nil
	default:
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
}
