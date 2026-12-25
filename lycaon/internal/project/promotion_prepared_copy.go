package project

import (
	"bufio"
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

const (
	stageManifestFilename = "promotion-stage.json"
	stageStateFilename    = "promotion-stage-state.json"
	stageGitFilename      = "promotion-stage-git.json"
	stageExtraFilename    = "promotion-stage-extra.ndjson"
)

// stageManifest is written once before StagePath is created (or before a
// staged copy is removed), recording every planned entry in copy order.
type stageManifest struct {
	StagePath string             `json:"stage_path"`
	Entries   []stageEntryRecord `json:"entries"`
}

// stageState holds the small mutable lifecycle flags for StagePath so state
// transitions never rewrite the full manifest.
type stageState struct {
	StagePath      string `json:"stage_path"`
	StageID        string `json:"stage_id,omitempty"`
	CopyDone       bool   `json:"copy_done,omitempty"`
	GitInitActive  bool   `json:"git_init_active,omitempty"`
	Removing       bool   `json:"removing,omitempty"`
	RemovalRefused bool   `json:"removal_refused,omitempty"`
}

type stageEntryRecord struct {
	Rel    string `json:"rel"`
	Kind   string `json:"kind"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Target string `json:"target,omitempty"`
}

// stageTestHooks lets tests interrupt real stage/removal steps and observe
// stage-record writes. All fields are nil in production.
type stageTestHooks struct {
	onRootCreated func(stageID string) error
	onDir         func(rel string) error
	onSymlink     func(rel, target string) error
	onFileCreated func(rel string) error
	afterChunk    func(rel string, written int64) error
	removeTree    func(path string) error
	onRecordWrite func(filename string, size int)
}

func stageDir(promotion *Promotion) string {
	dataDir := filepath.Dir(filepath.Dir(promotion.SourcePath))
	return HostDataDir(dataDir, promotion.ProjectID)
}

func stageFilePath(promotion *Promotion, name string) string {
	dir := stageDir(promotion)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, name)
}

func writeStageJSON(promotion *Promotion, name string, value any, hooks *stageTestHooks) error {
	dataDir := filepath.Dir(filepath.Dir(promotion.SourcePath))
	dir, err := EnsureHostDataDir(dataDir, promotion.ProjectID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	if err == nil && hooks != nil && hooks.onRecordWrite != nil {
		hooks.onRecordWrite(name, len(raw))
	}
	return err
}

func appendStageExtra(promotion *Promotion, entry stageEntryRecord, hooks *stageTestHooks) error {
	dataDir := filepath.Dir(filepath.Dir(promotion.SourcePath))
	dir, err := EnsureHostDataDir(dataDir, promotion.ProjectID)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, stageExtraFilename)
	existing, readErr := os.ReadFile(path)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	existing = append(existing, line...)
	existing = append(existing, '\n')
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path),
		Source:   bytes.NewReader(existing),
		Mode:     0o600,
		DirMode:  0o700,
	})
	if err == nil && hooks != nil && hooks.onRecordWrite != nil {
		hooks.onRecordWrite(stageExtraFilename, len(existing))
	}
	return err
}

func loadStageManifest(promotion *Promotion) (*stageManifest, error) {
	path := stageFilePath(promotion, stageManifestFilename)
	if path == "" {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m stageManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func loadStageState(promotion *Promotion) (*stageState, error) {
	path := stageFilePath(promotion, stageStateFilename)
	if path == "" {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s stageState
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func loadStageGitEntries(promotion *Promotion) (map[string]stageEntryRecord, error) {
	path := stageFilePath(promotion, stageGitFilename)
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []stageEntryRecord
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	out := make(map[string]stageEntryRecord, len(entries))
	for _, entry := range entries {
		out[entry.Rel] = entry
	}
	return out, nil
}

func loadStageExtraEntries(promotion *Promotion) (map[string]stageEntryRecord, error) {
	path := stageFilePath(promotion, stageExtraFilename)
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := map[string]stageEntryRecord{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry stageEntryRecord
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil, err
		}
		out[entry.Rel] = entry
	}
	return out, scanner.Err()
}

func clearStageRecord(promotion *Promotion) {
	for _, name := range []string{stageManifestFilename, stageStateFilename, stageGitFilename, stageExtraFilename} {
		if path := stageFilePath(promotion, name); path != "" {
			_ = os.Remove(path)
		}
	}
}

func stageRemovalRefused(promotion *Promotion) bool {
	if promotion == nil {
		return false
	}
	state, err := loadStageState(promotion)
	if err != nil {
		return false
	}
	return state.RemovalRefused
}

func markStageRemovalRefused(promotion *Promotion, hooks *stageTestHooks) {
	state, err := loadStageState(promotion)
	if err != nil {
		state = &stageState{StagePath: filepath.Clean(promotion.StagePath)}
	}
	state.RemovalRefused = true
	_ = writeStageJSON(promotion, stageStateFilename, state, hooks)
}

// snapshotTreeEntries walks rootPath once in sorted order and captures every
// entry's kind, size, SHA-256, or symlink target.
func snapshotTreeEntries(ctx context.Context, rootPath string) ([]stageEntryRecord, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	var entries []stageEntryRecord
	err = sandbox.SurveyWalk(ctx, rootPath, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		info, infoErr := entry.DirEntry.Info()
		if infoErr != nil {
			return sandbox.SurveyContinue, infoErr
		}
		rec, recErr := snapshotStageEntry(root, entry.Rel, info)
		if recErr != nil {
			return sandbox.SurveyContinue, recErr
		}
		entries = append(entries, rec)
		return sandbox.SurveyContinue, nil
	})
	return entries, err
}

// planStageCopy announces StagePath and every planned entry from SourcePath
// once before StagePath is created.
func planStageCopy(ctx context.Context, promotion *Promotion, hooks *stageTestHooks) (*stageManifest, *stageState, *workspace.CopyTreeRecorder, error) {
	clearStageRecord(promotion)
	entries, err := snapshotTreeEntries(ctx, promotion.SourcePath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("plan staged workspace: %w", err)
	}
	manifest := &stageManifest{
		StagePath: filepath.Clean(promotion.StagePath),
		Entries:   entries,
	}
	if err := writeStageJSON(promotion, stageManifestFilename, manifest, hooks); err != nil {
		return nil, nil, nil, fmt.Errorf("record staged workspace plan: %w", err)
	}
	state := &stageState{StagePath: manifest.StagePath}
	planned := make(map[string]stageEntryRecord, len(entries))
	for _, entry := range entries {
		planned[entry.Rel] = entry
	}
	rec := &workspace.CopyTreeRecorder{
		OnRootCreated: func(stageID string) error {
			if hooks != nil && hooks.onRootCreated != nil {
				if err := hooks.onRootCreated(stageID); err != nil {
					return err
				}
			}
			state.StageID = stageID
			return writeStageJSON(promotion, stageStateFilename, state, hooks)
		},
		OnDir: func(rel string) error {
			if hooks != nil && hooks.onDir != nil {
				if err := hooks.onDir(rel); err != nil {
					return err
				}
			}
			if _, ok := planned[rel]; !ok {
				return appendStageExtra(promotion, stageEntryRecord{Rel: rel, Kind: "dir"}, hooks)
			}
			return nil
		},
		OnSymlink: func(rel, target string) error {
			if hooks != nil && hooks.onSymlink != nil {
				if err := hooks.onSymlink(rel, target); err != nil {
					return err
				}
			}
			if want, ok := planned[rel]; !ok || want.Kind != "symlink" || want.Target != target {
				return appendStageExtra(promotion, stageEntryRecord{Rel: rel, Kind: "symlink", Target: target}, hooks)
			}
			return nil
		},
		OnFileCreated: func(rel string) error {
			if hooks != nil && hooks.onFileCreated != nil {
				return hooks.onFileCreated(rel)
			}
			return nil
		},
		AfterChunk: func(rel string, written int64) error {
			if hooks != nil && hooks.afterChunk != nil {
				return hooks.afterChunk(rel, written)
			}
			return nil
		},
		OnFileDone: func(rel, sha256Hex string, size int64) error {
			if want, ok := planned[rel]; !ok || want.Kind != "file" || want.Size != size || want.SHA256 != sha256Hex {
				return appendStageExtra(promotion, stageEntryRecord{Rel: rel, Kind: "file", SHA256: sha256Hex, Size: size}, hooks)
			}
			return nil
		},
	}
	return manifest, state, rec, nil
}

func recordStageCopyDone(promotion *Promotion, state *stageState, hooks *stageTestHooks) error {
	state.CopyDone = true
	return writeStageJSON(promotion, stageStateFilename, state, hooks)
}

func recordStageGitInitStart(promotion *Promotion, state *stageState, hooks *stageTestHooks) error {
	state.GitInitActive = true
	return writeStageJSON(promotion, stageStateFilename, state, hooks)
}

// recordStageGitInitDone records every entry git init created under
// StagePath/.git and clears GitInitActive, even when git init returned an error.
func recordStageGitInitDone(ctx context.Context, promotion *Promotion, state *stageState, hooks *stageTestHooks) error {
	gitDir := filepath.Join(promotion.StagePath, ".git")
	info, err := os.Lstat(gitDir)
	var gitEntries []stageEntryRecord
	if err == nil && info.IsDir() {
		gitEntries = append(gitEntries, stageEntryRecord{Rel: ".git", Kind: "dir"})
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
			gitEntries = append(gitEntries, rec)
			return sandbox.SurveyContinue, nil
		})
		if walkErr != nil {
			return walkErr
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(gitEntries) > 0 {
		if err := writeStageJSON(promotion, stageGitFilename, gitEntries, hooks); err != nil {
			return err
		}
	}
	state.GitInitActive = false
	return writeStageJSON(promotion, stageStateFilename, state, hooks)
}

func snapshotStageEntry(root *os.Root, slashRel string, info os.FileInfo) (stageEntryRecord, error) {
	rel := filepath.FromSlash(slashRel)
	switch {
	case info.IsDir():
		return stageEntryRecord{Rel: slashRel, Kind: "dir"}, nil
	case info.Mode()&os.ModeSymlink != 0:
		target, err := root.Readlink(rel)
		if err != nil {
			return stageEntryRecord{}, err
		}
		return stageEntryRecord{Rel: slashRel, Kind: "symlink", Target: target}, nil
	case info.Mode().IsRegular():
		sum, size, err := hashRootFile(root, rel)
		if err != nil {
			return stageEntryRecord{}, err
		}
		return stageEntryRecord{Rel: slashRel, Kind: "file", SHA256: sum, Size: size}, nil
	default:
		return stageEntryRecord{}, fmt.Errorf("unsupported entry %q", slashRel)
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
// everything inside it. It announces removal before deleting anything so an
// interrupted removal can finish on the next attempt, and records refusal in
// stage state so strandedCopy never re-hashes on Get/List.
func (e *PromotionEngine) removePreparedCopy(ctx context.Context, promotion *Promotion) error {
	if _, err := os.Lstat(promotion.StagePath); errors.Is(err, os.ErrNotExist) {
		clearStageRecord(promotion)
		return nil
	}
	if err := verifyPreparedCopy(ctx, promotion); err != nil {
		markStageRemovalRefused(promotion, e.stageHooks)
		return err
	}
	if err := announceStageRemoval(ctx, promotion, e.stageHooks); err != nil {
		return fmt.Errorf("announce prepared workspace removal: %w", err)
	}
	removeFn := os.RemoveAll
	if e.stageHooks != nil && e.stageHooks.removeTree != nil {
		removeFn = e.stageHooks.removeTree
	}
	if err := removeFn(promotion.StagePath); err != nil {
		return fmt.Errorf("remove prepared workspace: %w", err)
	}
	clearStageRecord(promotion)
	return nil
}

func announceStageRemoval(ctx context.Context, promotion *Promotion, hooks *stageTestHooks) error {
	liveStageID, err := fspath.EntryIdentity(promotion.StagePath)
	if err != nil {
		return err
	}
	// For staged/installed copies whose pre-stage manifest was cleared on
	// advance, snapshot the verified entries before setting Removing so an
	// interrupted removal still proves every remaining entry is host-owned.
	if _, mErr := loadStageManifest(promotion); errors.Is(mErr, os.ErrNotExist) {
		entries, snapErr := snapshotTreeEntries(ctx, promotion.StagePath)
		if snapErr != nil {
			return snapErr
		}
		manifest := &stageManifest{
			StagePath: filepath.Clean(promotion.StagePath),
			Entries:   entries,
		}
		if err := writeStageJSON(promotion, stageManifestFilename, manifest, hooks); err != nil {
			return err
		}
	}
	state, err := loadStageState(promotion)
	if err != nil {
		state = &stageState{StagePath: filepath.Clean(promotion.StagePath)}
	}
	state.StagePath = filepath.Clean(promotion.StagePath)
	state.StageID = liveStageID
	state.Removing = true
	state.RemovalRefused = false
	return writeStageJSON(promotion, stageStateFilename, state, hooks)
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
	if state, sErr := loadStageState(promotion); sErr == nil && state.Removing {
		return verifyRecordedPreparedCopy(ctx, promotion, state)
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
	state, _ := loadStageState(promotion)
	return verifyRecordedPreparedCopy(ctx, promotion, state)
}

// verifyRecordedPreparedCopy checks StagePath against the host's own durable
// stage manifest and state rather than the mutable draft workspace.
func verifyRecordedPreparedCopy(ctx context.Context, promotion *Promotion, state *stageState) error {
	manifest, err := loadStageManifest(promotion)
	if err != nil {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	if filepath.Clean(manifest.StagePath) != filepath.Clean(promotion.StagePath) {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	liveStageID, err := fspath.EntryIdentity(promotion.StagePath)
	if err != nil {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	if state != nil && state.StageID != "" && !fspath.SameEntryAcrossRestart(state.StageID, liveStageID) {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	stageRoot, err := os.OpenRoot(promotion.StagePath)
	if err != nil {
		return fmt.Errorf("open prepared workspace: %w", err)
	}
	defer func() { _ = stageRoot.Close() }()

	// If interrupted between os.Mkdir(StagePath) and recording StageID, an
	// announced empty StagePath holds nobody's work.
	if state == nil || state.StageID == "" {
		empty, emptyErr := dirIsEmptyStrict(promotion.StagePath)
		if emptyErr != nil || !empty {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
		return nil
	}

	expected, orderIndex, err := buildExpectedStageEntries(promotion, manifest)
	if err != nil {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}

	type observedEntry struct {
		rel  string
		info os.FileInfo
	}
	var observed []observedEntry
	err = sandbox.SurveyWalk(ctx, promotion.StagePath, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		entryInfo, infoErr := entry.DirEntry.Info()
		if infoErr != nil {
			return sandbox.SurveyContinue, fmt.Errorf("inspect prepared entry %q: %w", entry.Rel, infoErr)
		}
		observed = append(observed, observedEntry{rel: entry.Rel, info: entryInfo})
		return sandbox.SurveyContinue, nil
	})
	if err != nil {
		return err
	}

	// Find the highest planned index among observed entries so only the single
	// in-flight file at the frontier of an interrupted copy may be partial.
	maxPlannedIdx := -1
	for _, obs := range observed {
		if idx, ok := orderIndex[obs.rel]; ok && idx > maxPlannedIdx {
			maxPlannedIdx = idx
		}
	}

	for _, obs := range observed {
		if state.GitInitActive && (obs.rel == ".git" || strings.HasPrefix(obs.rel, ".git/")) {
			if obs.rel == ".git" && !obs.info.IsDir() {
				return fmt.Errorf("prepared workspace changed; it was preserved")
			}
			continue
		}
		want, ok := expected[obs.rel]
		if !ok {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
		allowPartial := !state.CopyDone && !state.Removing && orderIndex[obs.rel] == maxPlannedIdx
		if err := matchRecordedStageEntry(stageRoot, filepath.FromSlash(obs.rel), obs.info, want, allowPartial); err != nil {
			return err
		}
	}
	return nil
}

func dirIsEmptyStrict(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

func buildExpectedStageEntries(promotion *Promotion, manifest *stageManifest) (map[string]stageEntryRecord, map[string]int, error) {
	expected := make(map[string]stageEntryRecord, len(manifest.Entries))
	orderIndex := make(map[string]int, len(manifest.Entries))
	for i, entry := range manifest.Entries {
		expected[entry.Rel] = entry
		orderIndex[entry.Rel] = i
	}
	gitEntries, err := loadStageGitEntries(promotion)
	if err != nil {
		return nil, nil, err
	}
	for rel, entry := range gitEntries {
		expected[rel] = entry
	}
	extraEntries, err := loadStageExtraEntries(promotion)
	if err != nil {
		return nil, nil, err
	}
	for rel, entry := range extraEntries {
		expected[rel] = entry
	}
	return expected, orderIndex, nil
}

func matchRecordedStageEntry(stageRoot *os.Root, rel string, info os.FileInfo, want stageEntryRecord, allowPartial bool) error {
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
		if !info.Mode().IsRegular() {
			return fmt.Errorf("prepared workspace changed; it was preserved")
		}
		// An announced file that is still empty or an in-flight frontier file
		// from an interrupted copy holds no user edits.
		if allowPartial && info.Size() < want.Size {
			return nil
		}
		if info.Size() != want.Size {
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
