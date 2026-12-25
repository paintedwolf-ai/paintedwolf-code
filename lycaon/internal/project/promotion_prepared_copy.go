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

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/workspace"
)

const (
	stageManifestFilename = "promotion-stage.json"
	stageStateFilename    = "promotion-stage-state.json"
)

// errPreparedCopyChanged is returned only when StagePath is proven to contain
// an entry the host did not write (or was replaced/modified). I/O, permission,
// and context cancellation errors are returned unwrapped so callers do not
// record RemovalRefused or overwrite an unread stage state.
var errPreparedCopyChanged = errors.New("prepared workspace changed; it was preserved")

// stageManifest is written once before StagePath is created (or before a
// staged copy is removed), recording every planned entry in copy order.
type stageManifest struct {
	StagePath string                `json:"stage_path"`
	RootMode  os.FileMode           `json:"root_mode,omitempty"`
	Entries   []workspace.TreeEntry `json:"entries"`
}

// stageState holds the small O(1) mutable lifecycle flags for StagePath (and
// the bounded .git entries when InitGit runs) so state transitions never
// rewrite the full manifest.
//
// Authority between the DB row and stageState:
//   - The DB row (promotion.Phase and promotion.ManifestSHA256) decides which
//     phase the promotion is in.
//   - While Phase == PromotionQueued (ManifestSHA256 == ""), stageManifest +
//     stageState govern StagePath.
//   - Once Phase is staged/installed (ManifestSHA256 != ""), ManifestSHA256
//     governs StagePath unless stageState.Removing is true (an interrupted
//     removal of a copy already verified against ManifestSHA256).
type stageState struct {
	StagePath      string                `json:"stage_path"`
	StageID        string                `json:"stage_id,omitempty"`
	TempName       string                `json:"temp_name,omitempty"`
	GitEntries     []workspace.TreeEntry `json:"git_entries,omitempty"`
	Removing       bool                  `json:"removing,omitempty"`
	RemovalRefused bool                  `json:"removal_refused,omitempty"`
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

func clearStageRecord(promotion *Promotion) {
	for _, name := range []string{stageManifestFilename, stageStateFilename} {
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
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		// Fail closed when the state file exists but cannot be read.
		return true
	}
	return state.RemovalRefused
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
func recordStagePlan(promotion *Promotion, entries []workspace.TreeEntry, rootMode os.FileMode, hooks *stageTestHooks) (*stageManifest, *stageState, *workspace.CopyTreeRecorder, error) {
	clearStageRecord(promotion)
	manifest := &stageManifest{
		StagePath: filepath.Clean(promotion.StagePath),
		RootMode:  rootMode.Perm(),
		Entries:   entries,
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
	gitEntries := []workspace.TreeEntry{{Rel: ".git", Kind: "dir", Mode: info.Mode().Perm()}}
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
// interrupted removal can finish on the next attempt, and records
// RemovalRefused ONLY when an entry is proven foreign (never on unreadable
// state, I/O errors, or context cancellation).
func (e *PromotionEngine) removePreparedCopy(ctx context.Context, promotion *Promotion) error {
	if _, err := os.Lstat(promotion.StagePath); errors.Is(err, os.ErrNotExist) {
		clearStageRecord(promotion)
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect prepared workspace: %w", err)
	}
	if err := verifyPreparedCopy(ctx, promotion); err != nil {
		if errors.Is(err, errPreparedCopyChanged) {
			markStageRemovalRefused(promotion, e.stageHooks)
		}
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
		entries, _, _, snapErr := workspace.PlanTreeExact(ctx, promotion.StagePath)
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
	} else if mErr != nil {
		return mErr
	}
	state, err := loadStageState(promotion)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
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
		return errPreparedCopyChanged
	}
	state, stateErr := loadStageState(promotion)
	if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
		return fmt.Errorf("read prepared workspace state: %w", stateErr)
	}
	if state != nil && state.Removing {
		_, err = verifyRecordedPreparedCopy(ctx, promotion, state, false)
		return err
	}
	if promotion.ManifestSHA256 != "" {
		digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
		if err != nil {
			return fmt.Errorf("hash prepared workspace: %w", err)
		}
		if digest != promotion.ManifestSHA256 {
			return errPreparedCopyChanged
		}
		return nil
	}
	_, err = verifyRecordedPreparedCopy(ctx, promotion, state, false)
	return err
}

// verifyRecordedPreparedCopy checks StagePath against the host's own durable
// stage manifest and state rather than the mutable draft workspace. One rule
// holds in every phase: entries at the host-only TempName belong to the host
// (unless requireComplete is true, which demands the finished copy), entries
// at a planned name must match the plan completely, and anything else is
// foreign. When requireComplete is true it also verifies that every expected
// entry is present and returns the TreeSHA256 digest computed in the same walk.
func verifyRecordedPreparedCopy(ctx context.Context, promotion *Promotion, state *stageState, requireComplete bool) (string, error) {
	manifest, err := loadStageManifest(promotion)
	if errors.Is(err, os.ErrNotExist) {
		return "", errPreparedCopyChanged
	}
	if err != nil {
		return "", fmt.Errorf("read prepared workspace plan: %w", err)
	}
	if filepath.Clean(manifest.StagePath) != filepath.Clean(promotion.StagePath) {
		return "", errPreparedCopyChanged
	}
	liveStageID, err := fspath.EntryIdentity(promotion.StagePath)
	if err != nil {
		return "", fmt.Errorf("identify prepared workspace: %w", err)
	}
	if state != nil && state.StagePath != "" && filepath.Clean(state.StagePath) != filepath.Clean(promotion.StagePath) {
		return "", errPreparedCopyChanged
	}
	if state != nil && state.StageID != "" && !fspath.SameEntryAcrossRestart(state.StageID, liveStageID) {
		return "", errPreparedCopyChanged
	}
	stageRoot, err := os.OpenRoot(promotion.StagePath)
	if err != nil {
		return "", fmt.Errorf("open prepared workspace: %w", err)
	}
	defer func() { _ = stageRoot.Close() }()

	// If interrupted between os.Mkdir(StagePath) and recording StageID, an
	// announced empty StagePath holds nobody's work.
	if state == nil || state.StageID == "" {
		if requireComplete {
			return "", errPreparedCopyChanged
		}
		empty, emptyErr := dirIsEmptyStrict(promotion.StagePath)
		if emptyErr != nil {
			return "", fmt.Errorf("read prepared workspace: %w", emptyErr)
		}
		if !empty {
			return "", errPreparedCopyChanged
		}
		return "", nil
	}

	var digest *workspace.TreeDigest
	if requireComplete {
		rootInfo, statErr := stageRoot.Stat(".")
		if statErr != nil {
			return "", fmt.Errorf("inspect prepared workspace root: %w", statErr)
		}
		if manifest.RootMode != 0 && rootInfo.Mode().Perm() != manifest.RootMode.Perm() {
			return "", errPreparedCopyChanged
		}
		digest = workspace.NewTreeDigest(rootInfo)
	}

	expected := buildExpectedStageEntries(manifest, state)
	seen := 0

	err = sandbox.SurveyWalk(ctx, promotion.StagePath, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if err := ctx.Err(); err != nil {
			return sandbox.SurveyStop, err
		}
		if !requireComplete && isStageTempEntry(entry.Rel, state.TempName) {
			return sandbox.SurveyContinue, nil
		}
		entryInfo, infoErr := entry.DirEntry.Info()
		if infoErr != nil {
			return sandbox.SurveyStop, fmt.Errorf("inspect prepared entry %q: %w", entry.Rel, infoErr)
		}
		want, ok := expected[entry.Rel]
		if !ok {
			return sandbox.SurveyStop, errPreparedCopyChanged
		}
		if err := matchRecordedStageEntry(stageRoot, entry.Rel, entryInfo, want, digest); err != nil {
			return sandbox.SurveyStop, err
		}
		seen++
		return sandbox.SurveyContinue, nil
	})
	if err != nil {
		return "", err
	}
	if requireComplete {
		if seen != len(expected) {
			return "", errPreparedCopyChanged
		}
		return digest.Sum(), nil
	}
	return "", nil
}

func isStageTempEntry(rel, tempName string) bool {
	if tempName == "" {
		return false
	}
	for part := range strings.SplitSeq(rel, "/") {
		if part == tempName {
			return true
		}
	}
	return false
}

func dirIsEmptyStrict(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

func buildExpectedStageEntries(manifest *stageManifest, state *stageState) map[string]workspace.TreeEntry {
	expected := make(map[string]workspace.TreeEntry, len(manifest.Entries)+len(state.GitEntries))
	for _, entry := range manifest.Entries {
		expected[entry.Rel] = entry
	}
	for _, entry := range state.GitEntries {
		expected[entry.Rel] = entry
	}
	return expected
}

func matchRecordedStageEntry(stageRoot *os.Root, slashRel string, info os.FileInfo, want workspace.TreeEntry, digest *workspace.TreeDigest) error {
	rel := filepath.FromSlash(slashRel)
	switch want.Kind {
	case "dir":
		if !info.IsDir() {
			return errPreparedCopyChanged
		}
		if digest != nil {
			if want.Mode != 0 && info.Mode().Perm() != want.Mode {
				return errPreparedCopyChanged
			}
			digest.AddDir(slashRel, info)
		}
		return nil
	case "symlink":
		if info.Mode()&os.ModeSymlink == 0 {
			return errPreparedCopyChanged
		}
		target, err := stageRoot.Readlink(rel)
		if err != nil {
			return fmt.Errorf("readlink prepared entry %q: %w", rel, err)
		}
		if target != want.Target {
			return errPreparedCopyChanged
		}
		if digest != nil {
			digest.AddSymlink(slashRel, info, target)
		}
		return nil
	case "file":
		if !info.Mode().IsRegular() || info.Size() != want.Size {
			return errPreparedCopyChanged
		}
		if digest != nil {
			if want.Mode != 0 && info.Mode().Perm() != want.Mode {
				return errPreparedCopyChanged
			}
			f, err := stageRoot.Open(rel)
			if err != nil {
				return fmt.Errorf("open prepared entry %q: %w", rel, err)
			}
			sum, size, err := digest.AddFile(slashRel, info, f)
			closeErr := f.Close()
			if err != nil {
				return fmt.Errorf("hash prepared entry %q: %w", rel, err)
			}
			if closeErr != nil {
				return fmt.Errorf("close prepared entry %q: %w", rel, closeErr)
			}
			if size != want.Size || sum != want.SHA256 {
				return errPreparedCopyChanged
			}
			return nil
		}
		sum, size, err := hashRootFile(stageRoot, rel)
		if err != nil {
			return fmt.Errorf("hash prepared entry %q: %w", rel, err)
		}
		if size != want.Size || sum != want.SHA256 {
			return errPreparedCopyChanged
		}
		return nil
	default:
		return errPreparedCopyChanged
	}
}
