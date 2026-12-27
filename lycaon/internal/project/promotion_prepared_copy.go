package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/workspace"
)

const (
	stageManifestFilename = "promotion-stage.json"
	stageStateFilename    = "promotion-stage-state.json"
)

// An identity or inventory mismatch prevents removal, as does missing proof
// of identity. Read errors stay separate so a failed inspection records no refusal.
var errPreparedCopyChanged = errors.New("prepared workspace changed; it was preserved")

// The plan written before copying distinguishes an empty draft from one
// emptied after the copy. Removal leaves the original plan untouched.
type stageManifest struct {
	StagePath string               `json:"stage_path"`
	SourceID  string               `json:"source_id"`
	RootMode  os.FileMode          `json:"root_mode"`
	Entries   []fseffect.TreeEntry `json:"entries"`
}

// A restart needs the verified subset and its origin from the same write.
// Without affirmative proof of an empty draft the surviving folder is checked.
type stageRemoval struct {
	stageManifest
	EmptyDraft bool `json:"empty_draft,omitempty"`
}

// The database digest governs a staged copy until removal starts. A
// restart then checks the remaining entries against the verified subset.
type stageState struct {
	StagePath      string               `json:"stage_path"`
	StageID        string               `json:"stage_id,omitempty"`
	TempName       string               `json:"temp_name,omitempty"`
	GitEntries     []fseffect.TreeEntry `json:"git_entries,omitempty"`
	Removal        *stageRemoval        `json:"removal,omitempty"`
	RemovalRefused bool                 `json:"removal_refused,omitempty"`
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

func loadStageManifest(promotion *Promotion) (*stageManifest, error) {
	path := stageFilePath(promotion, stageManifestFilename)
	if path == "" {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m := stageManifest{RootMode: os.ModeIrregular}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m.StagePath != filepath.Clean(promotion.StagePath) || m.SourceID == "" || m.Entries == nil || m.RootMode != m.RootMode.Perm() {
		return nil, errors.New("incomplete draft copy plan")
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

func clearStageRecord(promotion *Promotion) {
	for _, name := range []string{stageManifestFilename, stageStateFilename} {
		if path := stageFilePath(promotion, name); path != "" {
			_ = os.Remove(path)
		}
	}
}

func stageRemovalStopped(promotion *Promotion) bool {
	if promotion == nil {
		return false
	}
	state, err := loadStageState(promotion)
	if errors.Is(err, os.ErrNotExist) {
		// A queued folder with no recorded creator may belong to someone else.
		return promotion.Phase == PromotionQueued
	}
	if err != nil {
		// Fail closed when the state file exists but cannot be read.
		return true
	}
	return state.Removal != nil || state.RemovalRefused
}

func markStageRemovalRefused(promotion *Promotion, hooks *stageTestHooks) {
	state, err := loadStageState(promotion)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			// Never overwrite an unreadable state file.
			return
		}
		state = &stageState{StagePath: filepath.Clean(promotion.StagePath)}
	}
	state.RemovalRefused = true
	_ = writeStageJSON(promotion, stageStateFilename, state, hooks)
}

// recordStagePlan announces StagePath and every planned entry from SourcePath
// once before StagePath is created.
func recordStagePlan(promotion *Promotion, source *promotionTree, hooks *stageTestHooks) (*stageManifest, *stageState, *workspace.CopyTreeRecorder, error) {
	clearStageRecord(promotion)
	manifest := &stageManifest{
		StagePath: filepath.Clean(promotion.StagePath),
		SourceID:  source.identity,
		RootMode:  source.RootMode,
		Entries:   source.Entries,
	}
	// Store an explicit empty list so a missing field proves nothing.
	if manifest.Entries == nil {
		manifest.Entries = []fseffect.TreeEntry{}
	}
	if err := writeStageJSON(promotion, stageManifestFilename, manifest, hooks); err != nil {
		return nil, nil, nil, fmt.Errorf("record staged workspace plan: %w", err)
	}
	state := &stageState{
		StagePath: manifest.StagePath,
		TempName:  ".paintedwolf-stage-tmp-" + uuid.NewString(),
	}
	rec := &workspace.CopyTreeRecorder{
		TempName: state.TempName,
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
				return hooks.onDir(rel)
			}
			return nil
		},
		OnSymlink: func(rel, target string) error {
			if hooks != nil && hooks.onSymlink != nil {
				return hooks.onSymlink(rel, target)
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
	}
	return manifest, state, rec, nil
}

// stageGitInit prepares .git inside a host-only temporary directory (state.TempName),
// records every generated entry in state.GitEntries, and atomically renames
// <TempName>/.git to <StagePath>/.git so an interrupted git init never leaves
// unrecorded files under .git.
func (e *PromotionEngine) stageGitInit(ctx context.Context, promotion *Promotion, state *stageState) error {
	if existing, err := os.Lstat(filepath.Join(promotion.StagePath, ".git")); err == nil {
		if existing.IsDir() {
			return nil
		}
		return fmt.Errorf("staged workspace already contains non-directory .git")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect staged repository: %w", err)
	}
	if e.initGit == nil {
		return fmt.Errorf("git is not configured")
	}
	if state.TempName == "" {
		return fmt.Errorf("stage temporary name is not recorded")
	}
	tempDir := filepath.Join(promotion.StagePath, state.TempName)
	if err := os.Mkdir(tempDir, 0o700); err != nil {
		return fmt.Errorf("create staged repository workspace: %w", err)
	}
	if err := e.initGit(ctx, tempDir); err != nil {
		return fmt.Errorf("initialize staged repository: %w", err)
	}
	gitDir := filepath.Join(tempDir, ".git")
	info, err := os.Lstat(gitDir)
	if err != nil {
		return fmt.Errorf("inspect staged repository: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("staged repository .git is not a directory")
	}
	gitEntries := []fseffect.TreeEntry{{Rel: ".git", Kind: "dir", Mode: info.Mode().Perm()}}
	subEntries, _, _, planErr := workspace.PlanTreeExact(ctx, gitDir)
	if planErr != nil {
		return fmt.Errorf("plan staged repository: %w", planErr)
	}
	for _, entry := range subEntries {
		entry.Rel = ".git/" + entry.Rel
		gitEntries = append(gitEntries, entry)
	}
	state.GitEntries = gitEntries
	if err := writeStageJSON(promotion, stageStateFilename, state, e.stageHooks); err != nil {
		return fmt.Errorf("record staged repository: %w", err)
	}
	if err := fseffect.RenameNoReplace(promotion.StagePath, filepath.Join(state.TempName, ".git"), ".git"); err != nil {
		return fmt.Errorf("install staged repository: %w", err)
	}
	if err := os.Remove(tempDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove staged repository workspace: %w", err)
	}
	return nil
}

func isStageTempEntry(entry fseffect.TreeEntry, plannedDirs map[string]bool, tempName string, initGit bool) bool {
	if tempName == "" {
		return false
	}
	if entry.Kind == "file" && path.Base(entry.Rel) == tempName {
		parent := path.Dir(entry.Rel)
		return parent == "." || plannedDirs[parent]
	}
	if !initGit {
		return false
	}
	if entry.Rel == tempName || entry.Rel == tempName+"/.git" {
		return entry.Kind == "dir"
	}
	return strings.HasPrefix(entry.Rel, tempName+"/.git/")
}
