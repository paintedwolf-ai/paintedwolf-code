package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
)

// mountedRound is a worker branch whose files are only readable through its mount. The archive
// holds a checkpoint of it instead of its tree, and restore rebuilds the branch from that.
type mountedRound struct {
	root         string
	layout       workspace.JobMeta
	journal      recovery.WorkerLifecycleJournal
	checkpointID string
}

type mountedRounds struct {
	storeDir string
	rounds   []mountedRound
	releases []func() error
}

// saveMountedRounds saves the current changes of every mounted branch that no published checkpoint
// covers. The copies stay in tmpDir: the running worker's records name none of them.
func saveMountedRounds(ctx context.Context, configDir, tmpDir string, database db.DBTX) (*mountedRounds, error) {
	saved := &mountedRounds{storeDir: filepath.Join(tmpDir, "mounted-rounds")}
	branches, err := unsealedBranchTrees(ctx, configDir, database)
	if err != nil {
		return saved, err
	}
	var store *checkpoint.Store
	for _, root := range branches.names() {
		physical, layout, mounted, err := mountedLayout(configDir, root)
		if err != nil {
			return saved, err
		}
		if !mounted {
			continue
		}
		if store == nil {
			if store, err = checkpoint.NewStore(saved.storeDir); err != nil {
				return saved, err
			}
		}
		round, err := saved.save(ctx, configDir, physical, layout, store)
		if err != nil {
			return saved, &WorkerUnsavedError{Worker: branchWorkerName(ctx, database, root), Err: err}
		}
		round.root = root
		saved.rounds = append(saved.rounds, round)
	}
	return saved, nil
}

func mountedLayout(configDir, root string) (physical string, layout workspace.JobMeta, mounted bool, err error) {
	physical = filepath.Join(configDir, filepath.FromSlash(root))
	placed, ok, err := workerplacement.LookupBranch(configDir, root)
	if err != nil {
		return "", workspace.JobMeta{}, false, err
	}
	if ok {
		if !placed.Available {
			return "", workspace.JobMeta{}, false, &VolumeUnavailableError{Volume: placed.Folder.VolumeRoot}
		}
		physical = placed.Root
	}
	layout, err = workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(physical))
	if errors.Is(err, os.ErrNotExist) {
		return physical, layout, false, nil
	}
	if err != nil {
		return "", layout, false, fmt.Errorf("%w: worker layout %s: %w", ErrCaptureIncomplete, root, err)
	}
	return physical, layout, layout.PreparationKind == adapter.PreparationMounted, nil
}

func (m *mountedRounds) save(ctx context.Context, configDir, physical string, layout workspace.JobMeta, store *checkpoint.Store) (mountedRound, error) {
	journal, err := recovery.ReadWorkerJournal(enginepaths.WorkerRecoveryStateUnder(configDir), workspace.BranchName(physical))
	if err != nil {
		return mountedRound{}, err
	}
	checkpointID, served, release, err := workspace.SaveMountedBranch(ctx, physical, store)
	m.releases = append(m.releases, release)
	if err == nil && !served {
		checkpointID, err = settledCheckpoint(configDir, physical, journal)
	}
	return mountedRound{layout: layout, journal: journal, checkpointID: checkpointID}, err
}

// settledCheckpoint names the checkpoint that holds everything of a branch without a mount.
func settledCheckpoint(configDir, physical string, journal recovery.WorkerLifecycleJournal) (string, error) {
	if err := workspace.RefuseMountedBranch(physical); err != nil {
		return "", err
	}
	checkpointID := journal.LastPublishedCheckpointID
	if checkpointID == "" && len(journal.ParentCheckpointIDs) > 0 {
		checkpointID = journal.ParentCheckpointIDs[0]
	}
	if checkpointID == "" {
		return "", recovery.ErrNoValidCheckpoint
	}
	manifest, err := readCheckpointManifestOnDisk(filepath.Join(enginepaths.WorkerRecoveryRootUnder(configDir), "checkpoints"), checkpointID)
	if err != nil {
		return "", err
	}
	if recovery.StorageHoldsMore(journal.BackingDir, manifest) {
		return "", recovery.ErrActiveUnsealedWork
	}
	return checkpointID, nil
}

// addTo puts the saved checkpoints into the archive, and the records that lead a restored branch
// to them. The records describe a branch without a mount, which its next claim rebuilds.
func (m *mountedRounds) addTo(ctx context.Context, tmpDir string, files map[string]archiveSource) error {
	if len(m.rounds) == 0 {
		return nil
	}
	err := filepath.WalkDir(m.storeDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return errors.Join(err, ctx.Err())
		}
		rel, err := filepath.Rel(m.storeDir, path)
		if err != nil {
			return err
		}
		archived := archiveCheckpointStoreRel + "/" + filepath.ToSlash(rel)
		// A file beside the folders is the store's own pointer, which only the live store has.
		if filepath.Dir(rel) == "." || !durableWorkerRecoveryPath(archived, false) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files[archived] = archiveSource{path: path, kind: fileKindRegular, mode: info.Mode().Perm()}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%w: saved worker changes: %w", ErrCaptureIncomplete, err)
	}
	for _, round := range m.rounds {
		layout := round.layout
		layout.SnapshotComplete = false
		layout.ViewID, layout.PreparedViewID, layout.JournalPath, layout.CheckpointStoreDir = "", "", "", ""
		layout.LastPublishedCheckpointID = round.checkpointID
		if err := replaceLayout(tmpDir, round.root, layout, files); err != nil {
			return err
		}
		rel, raw, err := round.journal.MarshalAtCheckpoint(round.checkpointID)
		if err != nil {
			return err
		}
		path := filepath.Join(tmpDir, "journals", filepath.FromSlash(round.root)+".json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(path, raw, fileMode); err != nil {
			return fmt.Errorf("backup: write worker journal of %s: %w", round.root, err)
		}
		files[enginepaths.WorkerRecoveryDirName+"/state/"+rel] = archiveSource{path: path, kind: fileKindRegular, mode: fileMode}
	}
	return nil
}

// release gives up what the shared Git store holds for the archive's copies.
func (m *mountedRounds) release() {
	for _, release := range m.releases {
		if err := release(); err != nil {
			slog.Warn("release the Git objects of a saved worker round", "error", err)
		}
	}
}

// branchWorkerName is the name a person knows the branch's worker by.
func branchWorkerName(ctx context.Context, database db.DBTX, root string) string {
	var name string
	err := database.QueryRowContext(ctx, `
		SELECT COALESCE(w.name, j.agent_type) FROM worker_jobs j
		LEFT JOIN worker_rounds r ON r.job_id = j.id
		LEFT JOIN workers w ON w.id = r.worker_id
		WHERE j.workspace_relpath = ? ORDER BY j.created_at DESC, r.ordinal DESC LIMIT 1`, root).Scan(&name)
	if err != nil {
		return workspace.BranchName(root)
	}
	return name
}
