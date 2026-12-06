package session

import (
	"bytes"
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

const workspaceCheckpointMarkVersion = 1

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
	CheckpointID  string                `json:"checkpoint_id"`
	WorkspaceRoot string                `json:"workspace_root"`
	MultiRoot     bool                  `json:"multi_root"`
	RootIdentity  workspacePathIdentity `json:"root_identity"`
	AnchorRel     string                `json:"anchor_rel,omitempty"`
	AnchorAbsent  bool                  `json:"anchor_absent,omitempty"`
	Anchor        workspacePathIdentity `json:"anchor,omitempty"`
}

var workspaceMarkLocks sync.Map // clean workspace root -> *sync.Mutex

func lockWorkspaceMark(workspaceRoot string) func() {
	clean := filepath.Clean(strings.TrimSpace(workspaceRoot))
	mu, _ := workspaceMarkLocks.LoadOrStore(clean, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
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

// MarkWorkspaceAtCheckpoint atomically records that task.WorkspaceRoot currently holds
// checkpointID, along with its workspace directory identity so recreation or mutation is detected.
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
// with an intact workspace directory identity.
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

// ClearWorkspaceCheckpointMark removes any checkpoint mark recorded for task.WorkspaceRoot.
func ClearWorkspaceCheckpointMark(task *api.WorkerTask) {
	if task == nil {
		return
	}
	workspaceRoot := strings.TrimSpace(task.WorkspaceRoot)
	if workspaceRoot == "" {
		return
	}
	storeDir := CheckpointStoreDirForTask(task)
	unlock := lockWorkspaceMark(workspaceRoot)
	defer unlock()
	clearWorkspaceCheckpointMarkAllLocked(storeDir, workspaceRoot)
}

// ClearWorkspaceCheckpointMarkForRoot removes any checkpoint mark recorded for workspaceRoot.
func ClearWorkspaceCheckpointMarkForRoot(workspaceRoot string) {
	workspaceRoot = strings.TrimSpace(workspaceRoot)
	if workspaceRoot == "" {
		return
	}
	storeDir, _, _ := workspace.BranchCheckpoint(workspaceRoot)
	unlock := lockWorkspaceMark(workspaceRoot)
	defer unlock()
	clearWorkspaceCheckpointMarkAllLocked(storeDir, workspaceRoot)
}

func clearWorkspaceCheckpointMarkAllLocked(storeDir, workspaceRoot string) {
	clearWorkspaceCheckpointMarkLocked(storeDir, workspaceRoot)
	if branchStore, _, ok := workspace.BranchCheckpoint(workspaceRoot); ok && branchStore != "" && branchStore != storeDir {
		clearWorkspaceCheckpointMarkLocked(branchStore, workspaceRoot)
	}
	stateRoot := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Clean(workspaceRoot))))
	beside := filepath.Join(enginepaths.WorkerRecoveryRootUnder(stateRoot), "checkpoints")
	if beside != storeDir {
		clearWorkspaceCheckpointMarkLocked(beside, workspaceRoot)
	}
}

func clearWorkspaceCheckpointMarkLocked(storeDir, workspaceRoot string) {
	markPath := workspaceCheckpointMarkPath(storeDir, workspaceRoot)
	if markPath == "" {
		return
	}
	_ = os.Remove(markPath)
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
	mark := workspaceCheckpointMark{
		Version:       workspaceCheckpointMarkVersion,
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
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(markPath),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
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
