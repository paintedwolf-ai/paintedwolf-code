package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// branchWritersMu serializes changes of the writer records.
var branchWritersMu sync.Mutex

// branchWritersPath names the record of the commands started in a branch that has
// no mounted view, whose recovery record would name them.
func branchWritersPath(branchRoot string) string {
	return filepath.Join(enginepaths.MetaDirForBranchRoot(branchRoot), "writers.json")
}

func loadBranchWriters(branchRoot string) ([]adapter.ProcessIdentity, error) {
	raw, err := os.ReadFile(branchWritersPath(branchRoot))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var writers []adapter.ProcessIdentity
	if err == nil {
		err = json.Unmarshal(raw, &writers)
	}
	if err != nil {
		return nil, fmt.Errorf("read who was started in worker branch %s: %w", branchRoot, err)
	}
	return writers, nil
}

func recordBranchWriter(branchRoot string, pid int) error {
	writer, err := adapter.CurrentProcessIdentity(pid)
	if err != nil {
		return err
	}
	branchWritersMu.Lock()
	defer branchWritersMu.Unlock()
	writers, err := loadBranchWriters(branchRoot)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(append(recovery.StillRunning(writers), writer))
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(branchWritersPath(branchRoot)), Source: bytes.NewReader(raw), Mode: 0o600,
	})
	return err
}

// endBranchWriters ends every program started in a branch, by an earlier engine
// too, before its folder may go. After an error the folder has to stay, and the
// next call tries again. It writes nothing, so a full volume does not stop it.
func endBranchWriters(ctx context.Context, branchRoot string) error {
	root := filepath.Clean(branchRoot)
	branchWritersMu.Lock()
	defer branchWritersMu.Unlock()
	writers, err := loadBranchWriters(root)
	if err != nil || len(writers) == 0 {
		return err
	}
	if _, err := (recovery.RecordedProcessController{}).SettleProcesses(ctx, jobIDForBranch(root), "", writers); err != nil {
		return fmt.Errorf("worker branch %s is still in use: %w", root, err)
	}
	return os.Remove(branchWritersPath(root))
}
