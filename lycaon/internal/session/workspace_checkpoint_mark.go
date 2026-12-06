package session

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

const workspaceCheckpointMarkVersion = 2

type workspacePathIdentity struct {
	Dev         uint64 `json:"dev,omitempty"`
	Ino         uint64 `json:"ino,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
	Size        int64  `json:"size,omitempty"`
	MtimeNS     int64  `json:"mtime_ns,omitempty"`
	CtimeNS     int64  `json:"ctime_ns,omitempty"`
	BirthtimeNS int64  `json:"birthtime_ns,omitempty"`
}

type workspaceCheckpointMark struct {
	Version       int                   `json:"version"`
	ProcessID     string                `json:"process_id"`
	Generation    uint64                `json:"generation"`
	CheckpointID  string                `json:"checkpoint_id"`
	WorkspaceRoot string                `json:"workspace_root"`
	MultiRoot     bool                  `json:"multi_root"`
	RootIdentity  workspacePathIdentity `json:"root_identity"`
	AnchorRel     string                `json:"anchor_rel,omitempty"`
	AnchorAbsent  bool                  `json:"anchor_absent,omitempty"`
	Anchor        workspacePathIdentity `json:"anchor,omitempty"`
}

type refCountedLock struct {
	mu   sync.Mutex
	refs int
}

var (
	workspaceMarkStateMu sync.Mutex
	workspaceMarkProcID  = rand.Text()
	workspaceMarkNextGen uint64
	workspaceActiveMarks = make(map[string]uint64) // cleanRoot -> active mark generation
	workspaceLockTable   = make(map[string]*refCountedLock)
)

// lockWorkspaceMark serializes mark/sync operations for one workspace root and
// releases the lock table entry once no caller holds or waits on it.
func lockWorkspaceMark(workspaceRoot string) func() {
	clean := filepath.Clean(strings.TrimSpace(workspaceRoot))
	workspaceMarkStateMu.Lock()
	entry := workspaceLockTable[clean]
	if entry == nil {
		entry = &refCountedLock{}
		workspaceLockTable[clean] = entry
	}
	entry.refs++
	workspaceMarkStateMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		workspaceMarkStateMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(workspaceLockTable, clean)
		}
		workspaceMarkStateMu.Unlock()
	}
}

// SimulateEngineRestartForTest rotates the process-local mark ownership and drops
// in-memory mark generations without touching on-disk workspace or mark files.
func SimulateEngineRestartForTest() {
	workspaceMarkStateMu.Lock()
	workspaceMarkProcID = rand.Text()
	clear(workspaceActiveMarks)
	workspaceMarkStateMu.Unlock()
}

var (
	applyManifestEntryHookMu sync.RWMutex
	applyManifestEntryHook   func(store *checkpoint.Store, rootDir string, entry checkpoint.ManifestEntry) error
)

// SetApplyManifestEntryHookForTest wraps applyManifestEntryToRoot for tests that count
// applied manifest entries or inject partial-sync failures. Pass nil to restore default behavior.
func SetApplyManifestEntryHookForTest(fn func(store *checkpoint.Store, rootDir string, entry checkpoint.ManifestEntry, apply func() error) error) func() {
	applyManifestEntryHookMu.Lock()
	prev := applyManifestEntryHook
	if fn == nil {
		applyManifestEntryHook = nil
	} else {
		applyManifestEntryHook = func(store *checkpoint.Store, rootDir string, entry checkpoint.ManifestEntry) error {
			return fn(store, rootDir, entry, func() error {
				return applyManifestEntryToRoot(store, rootDir, entry)
			})
		}
	}
	applyManifestEntryHookMu.Unlock()
	return func() {
		applyManifestEntryHookMu.Lock()
		applyManifestEntryHook = prev
		applyManifestEntryHookMu.Unlock()
	}
}

func applyManifestEntry(store *checkpoint.Store, rootDir string, entry checkpoint.ManifestEntry) error {
	applyManifestEntryHookMu.RLock()
	hook := applyManifestEntryHook
	applyManifestEntryHookMu.RUnlock()
	if hook != nil {
		return hook(store, rootDir, entry)
	}
	return applyManifestEntryToRoot(store, rootDir, entry)
}

func workspaceCheckpointMarkPath(storeDir, workspaceRoot string) string {
	storeDir = strings.TrimSpace(storeDir)
	workspaceRoot = strings.TrimSpace(workspaceRoot)
	if storeDir == "" || workspaceRoot == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(filepath.Clean(workspaceRoot)))
	return filepath.Join(filepath.Dir(filepath.Clean(storeDir)), "workspace-marks", hex.EncodeToString(sum[:])+".json")
}

// WorkspaceCheckpointMarkPathForTest returns the on-disk mark path for a task.
func WorkspaceCheckpointMarkPathForTest(task *api.WorkerTask) string {
	if task == nil {
		return ""
	}
	return workspaceCheckpointMarkPath(CheckpointStoreDirForTask(task), task.WorkspaceRoot)
}

// MarkWorkspaceAtCheckpoint atomically records that task.WorkspaceRoot currently holds
// checkpointID for this engine process, along with its workspace directory identity.
func MarkWorkspaceAtCheckpoint(task *api.WorkerTask, checkpointID string) error {
	if task == nil {
		return nil
	}
	workspaceRoot := strings.TrimSpace(task.WorkspaceRoot)
	checkpointID = strings.TrimSpace(checkpointID)
	if workspaceRoot == "" || checkpointID == "" {
		return nil
	}
	store, manifest, ok, err := OpenTaskCheckpointStore(task, checkpointID)
	if err != nil || !ok {
		return err
	}
	roots, _ := workspace.LoadBranchRoots(workspaceRoot)
	unlock := lockWorkspaceMark(workspaceRoot)
	defer unlock()
	return markWorkspaceAtCheckpointLocked(workspaceRoot, store.RootDir(), manifest, roots)
}

// WorkspaceAtCheckpoint reports whether task.WorkspaceRoot currently holds checkpointID
// for this engine process with an intact workspace directory identity.
func WorkspaceAtCheckpoint(task *api.WorkerTask, checkpointID string) bool {
	if task == nil {
		return false
	}
	workspaceRoot := strings.TrimSpace(task.WorkspaceRoot)
	checkpointID = strings.TrimSpace(checkpointID)
	storeDir := CheckpointStoreDirForTask(task)
	if workspaceRoot == "" || checkpointID == "" || storeDir == "" {
		return false
	}
	roots, _ := workspace.LoadBranchRoots(workspaceRoot)
	unlock := lockWorkspaceMark(workspaceRoot)
	defer unlock()
	return workspaceAtCheckpointLocked(workspaceRoot, storeDir, checkpointID, len(roots) > 1)
}

// ClearWorkspaceCheckpointMark invalidates any checkpoint mark for task.WorkspaceRoot.
// The in-memory generation is dropped unconditionally before removing the on-disk file,
// and any non-ENOENT removal error is returned so callers do not mutate on a failed clear.
func ClearWorkspaceCheckpointMark(task *api.WorkerTask) error {
	if task == nil {
		return nil
	}
	workspaceRoot := strings.TrimSpace(task.WorkspaceRoot)
	if workspaceRoot == "" {
		return nil
	}
	storeDir := CheckpointStoreDirForTask(task)
	unlock := lockWorkspaceMark(workspaceRoot)
	defer unlock()
	return clearWorkspaceCheckpointMarkAllLocked(storeDir, workspaceRoot)
}

// ClearWorkspaceCheckpointMarkForRoot invalidates any checkpoint mark for workspaceRoot.
func ClearWorkspaceCheckpointMarkForRoot(workspaceRoot string) error {
	workspaceRoot = strings.TrimSpace(workspaceRoot)
	if workspaceRoot == "" {
		return nil
	}
	storeDir, _, _ := workspace.BranchCheckpoint(workspaceRoot)
	unlock := lockWorkspaceMark(workspaceRoot)
	defer unlock()
	return clearWorkspaceCheckpointMarkAllLocked(storeDir, workspaceRoot)
}

func clearWorkspaceCheckpointMarkAllLocked(storeDir, workspaceRoot string) error {
	cleanRoot := filepath.Clean(workspaceRoot)
	dropActiveMarkGeneration(cleanRoot)
	var errs []error
	if err := removeWorkspaceMarkFile(storeDir, cleanRoot); err != nil {
		errs = append(errs, err)
	}
	if branchStore, _, ok := workspace.BranchCheckpoint(cleanRoot); ok && branchStore != "" && branchStore != storeDir {
		if err := removeWorkspaceMarkFile(branchStore, cleanRoot); err != nil {
			errs = append(errs, err)
		}
	}
	stateRoot := filepath.Dir(filepath.Dir(filepath.Dir(cleanRoot)))
	beside := filepath.Join(enginepaths.WorkerRecoveryRootUnder(stateRoot), "checkpoints")
	if beside != storeDir {
		if err := removeWorkspaceMarkFile(beside, cleanRoot); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func clearWorkspaceCheckpointMarkLocked(storeDir, workspaceRoot string) error {
	cleanRoot := filepath.Clean(workspaceRoot)
	dropActiveMarkGeneration(cleanRoot)
	return removeWorkspaceMarkFile(storeDir, cleanRoot)
}

func dropActiveMarkGeneration(cleanRoot string) {
	workspaceMarkStateMu.Lock()
	delete(workspaceActiveMarks, cleanRoot)
	workspaceMarkStateMu.Unlock()
}

func removeWorkspaceMarkFile(storeDir, cleanRoot string) error {
	markPath := workspaceCheckpointMarkPath(storeDir, cleanRoot)
	if markPath == "" {
		return nil
	}
	if err := os.Remove(markPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear workspace checkpoint mark %q: %w", markPath, err)
	}
	return nil
}

func markWorkspaceAtCheckpointLocked(workspaceRoot, storeDir string, manifest checkpoint.Manifest, roots []projectroot.RootRef) error {
	cleanRoot := filepath.Clean(workspaceRoot)
	markPath := workspaceCheckpointMarkPath(storeDir, cleanRoot)
	if markPath == "" || strings.TrimSpace(manifest.CheckpointID) == "" {
		return nil
	}
	rootID, ok := statDirIdentity(cleanRoot)
	if !ok {
		return fmt.Errorf("workspace root %q is not a directory", cleanRoot)
	}
	workspaceMarkStateMu.Lock()
	workspaceMarkNextGen++
	gen := workspaceMarkNextGen
	procID := workspaceMarkProcID
	workspaceMarkStateMu.Unlock()

	mark := workspaceCheckpointMark{
		Version:       workspaceCheckpointMarkVersion,
		ProcessID:     procID,
		Generation:    gen,
		CheckpointID:  manifest.CheckpointID,
		WorkspaceRoot: cleanRoot,
		MultiRoot:     len(roots) > 1,
		RootIdentity:  rootID,
	}
	if err := populateAnchorIdentity(&mark, cleanRoot, manifest, roots); err != nil {
		return err
	}
	raw, err := json.Marshal(mark)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(markPath), 0o700); err != nil {
		return err
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(markPath),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	}); err != nil {
		return err
	}
	workspaceMarkStateMu.Lock()
	if workspaceMarkProcID == procID {
		workspaceActiveMarks[cleanRoot] = gen
	}
	workspaceMarkStateMu.Unlock()
	return nil
}

func populateAnchorIdentity(mark *workspaceCheckpointMark, cleanRoot string, manifest checkpoint.Manifest, roots []projectroot.RootRef) error {
	replaced := checkpointNonDirectoryEntries(manifest)
	var deletedAnchor string
	for _, entry := range manifest.Entries {
		if beneathCheckpointNonDirectory(entry.Path, replaced) {
			continue
		}
		rel, ok := manifestEntryWorkspaceRel(entry, roots)
		if !ok {
			continue
		}
		if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
			if deletedAnchor == "" {
				deletedAnchor = rel
			}
			continue
		}
		info, err := os.Lstat(filepath.Join(cleanRoot, rel))
		if err != nil {
			return err
		}
		id, ok := capturePathIdentity(info)
		if !ok {
			return fmt.Errorf("unable to capture identity for %q", rel)
		}
		mark.AnchorRel = rel
		mark.Anchor = id
		return nil
	}
	if deletedAnchor != "" {
		if _, err := os.Lstat(filepath.Join(cleanRoot, deletedAnchor)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("deleted anchor %q still exists", deletedAnchor)
		}
		mark.AnchorRel = deletedAnchor
		mark.AnchorAbsent = true
	}
	return nil
}

func manifestEntryWorkspaceRel(entry checkpoint.ManifestEntry, roots []projectroot.RootRef) (string, bool) {
	if !filepath.IsLocal(entry.Path.Rel) || entry.Path.Rel == "." {
		return "", false
	}
	rel := filepath.FromSlash(entry.Path.Rel)
	if len(roots) <= 1 {
		return rel, true
	}
	rootID := strings.TrimSpace(entry.Path.RootID)
	for _, root := range roots {
		if root.ID == rootID {
			dir, err := projectroot.BranchDirForID(root.ID)
			if err != nil {
				return "", false
			}
			return filepath.Join(dir, rel), true
		}
	}
	return "", false
}

func workspaceAtCheckpointLocked(workspaceRoot, storeDir, checkpointID string, multiRoot bool) bool {
	cleanRoot := filepath.Clean(workspaceRoot)
	workspaceMarkStateMu.Lock()
	activeGen, hasActive := workspaceActiveMarks[cleanRoot]
	procID := workspaceMarkProcID
	workspaceMarkStateMu.Unlock()
	if !hasActive || activeGen == 0 {
		return false
	}
	markPath := workspaceCheckpointMarkPath(storeDir, cleanRoot)
	if markPath == "" || strings.TrimSpace(checkpointID) == "" {
		return false
	}
	raw, err := os.ReadFile(markPath) //nolint:gosec // Mark path is derived from storeDir and hashed workspaceRoot.
	if err != nil {
		return false
	}
	var mark workspaceCheckpointMark
	if err := json.Unmarshal(raw, &mark); err != nil {
		return false
	}
	if mark.Version != workspaceCheckpointMarkVersion ||
		mark.ProcessID != procID ||
		mark.Generation != activeGen ||
		mark.CheckpointID != checkpointID ||
		mark.WorkspaceRoot != cleanRoot ||
		mark.MultiRoot != multiRoot {
		return false
	}
	rootID, ok := statDirIdentity(cleanRoot)
	if !ok || rootID != mark.RootIdentity {
		return false
	}
	return anchorMatches(cleanRoot, mark)
}

func statDirIdentity(dir string) (workspacePathIdentity, bool) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return workspacePathIdentity{}, false
	}
	return capturePathIdentity(info)
}

func anchorMatches(cleanRoot string, mark workspaceCheckpointMark) bool {
	if mark.AnchorRel == "" {
		return true
	}
	abs := filepath.Join(cleanRoot, mark.AnchorRel)
	if mark.AnchorAbsent {
		_, err := os.Lstat(abs)
		return errors.Is(err, os.ErrNotExist)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return false
	}
	id, ok := capturePathIdentity(info)
	return ok && id == mark.Anchor
}

func validateCheckpointBranchRoots(task *api.WorkerTask, roots []projectroot.RootRef, manifest checkpoint.Manifest) error {
	if len(roots) <= 1 {
		return nil
	}
	replaced := checkpointNonDirectoryEntries(manifest)
	for _, entry := range manifest.Entries {
		if beneathCheckpointNonDirectory(entry.Path, replaced) {
			continue
		}
		if _, err := checkpointBranchDir(task, roots, entry.Path.RootID); err != nil {
			return err
		}
	}
	return nil
}
