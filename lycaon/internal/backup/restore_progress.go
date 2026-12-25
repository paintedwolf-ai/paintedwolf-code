package backup

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
)

const restoreProgressName = ".restore-progress.json"

type restoreProgress struct {
	Version   int    `json:"version"`
	Identity  string `json:"identity"`
	Completed int    `json:"completed"`
}

// Progress is an optional, versioned cursor bound to the immutable decision.
// Older binaries safely replay files if they do not understand this hint.
func (r *pendingRestore) checkpointProgress() error {
	if r.progressUnavailable {
		return nil
	}
	identity, err := r.progressBinding()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(restoreProgress{Version: 1, Identity: identity, Completed: r.completed})
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{Location: fseffect.PathLocation(filepath.Join(r.marker.StagingDir, restoreProgressName)), Source: bytes.NewReader(raw), Mode: fileMode})
	return err
}

func (r *pendingRestore) progressBinding() (string, error) {
	if r.progressIdentity != "" {
		return r.progressIdentity, nil
	}
	decision := r.marker
	decision.FailedAt = ""
	decision.FailureDetail = ""
	raw, err := json.Marshal(decision)
	if err != nil {
		return "", err
	}
	r.progressIdentity = fmt.Sprintf("%x", sha256.Sum256(raw))
	return r.progressIdentity, nil
}

// loadProgress skips the recorded steps only if the disk confirms all of them.
// The decision and staged payloads remain authoritative, so anything else that
// the cursor or its check finds replays every step.
func (r *pendingRestore) loadProgress() {
	recorded := r.readProgress()
	for step := range recorded {
		if !r.stepOnDisk(step) {
			return
		}
	}
	r.completed = recorded
}

func (r *pendingRestore) readProgress() int {
	path := filepath.Join(r.marker.StagingDir, restoreProgressName)
	info, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if !info.Mode().IsRegular() {
		// Do not replace an unexpected object just to persist an optional hint.
		r.progressUnavailable = true
		return 0
	}
	if info.Size() > 4096 {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var progress restoreProgress
	if err := decoder.Decode(&progress); err != nil {
		return 0
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return 0
	}
	identity, err := r.progressBinding()
	if err != nil || progress.Version != 1 || progress.Identity != identity {
		return 0
	}
	if progress.Completed < 0 || progress.Completed > len(r.marker.Files)+len(r.marker.DeleteRelPaths) {
		return 0
	}
	return progress.Completed
}

func (r *pendingRestore) stepOnDisk(step int) bool {
	root := filepath.Dir(r.markerPath)
	if step >= len(r.marker.Files) {
		rel := r.marker.DeleteRelPaths[step-len(r.marker.Files)]
		_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
		return os.IsNotExist(err)
	}
	entry := r.marker.Files[step]
	destination := filepath.Join(root, filepath.FromSlash(r.marker.liveRelPath(entry.RelPath)))
	info, err := os.Lstat(destination)
	if err != nil {
		return false
	}
	if entry.Kind == fileKindSymlink {
		if info.Mode()&os.ModeSymlink == 0 {
			return false
		}
	} else if !info.Mode().IsRegular() {
		return false
	}
	sum, size, err := installedDigest(destination, entry.Kind)
	return err == nil && sum == entry.SHA256 && size == entry.Size
}
