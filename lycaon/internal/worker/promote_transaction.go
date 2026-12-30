package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// promoteTransaction runs a promotion's exact byte plans through the one promotion transaction.
type promoteTransaction struct {
	txn   *checkpoint.Transaction
	plans []promoteMutation
	// afterCommit closes what the promotion joined, once its commit fact is durable.
	afterCommit func() error
}

func beginPromoteTransactionWith(dataDir, jobID string, plans []promoteMutation, effects checkpoint.TransactionConfig) (*promoteTransaction, error) {
	effects.Dir, effects.ID = promoteTransactionDir(dataDir, jobID), promoteTransactionID(jobID)
	if err := os.MkdirAll(filepath.Dir(effects.Dir), 0o700); err != nil {
		return nil, fmt.Errorf("create promote transaction directory: %w", err)
	}
	txn, err := checkpoint.BeginTransaction(effects)
	if err != nil {
		return nil, err
	}
	return &promoteTransaction{txn: txn, plans: append([]promoteMutation(nil), plans...)}, nil
}

// promoteTransactionID binds a transaction to its job, whatever characters a job ID holds.
func promoteTransactionID(jobID string) string { return "job-" + hex.EncodeToString([]byte(jobID)) }

func jobIDFromPromoteTransactionID(id string) (string, bool) {
	if len(id) < 4 || id[:4] != "job-" {
		return "", false
	}
	raw, err := hex.DecodeString(id[4:])
	return string(raw), err == nil
}

func (tx *promoteTransaction) apply(ctx context.Context, promote PromoteRoots, task *api.WorkerTask) error {
	if len(tx.plans) == 0 {
		return nil
	}
	roots, changes, err := promoteChanges(promote, task, tx.plans)
	if err != nil {
		return errors.Join(err, tx.txn.Rollback(context.WithoutCancel(ctx)))
	}
	verify := func() error {
		return verifyPromoteOriginals(ctx, promote, task, tx.plans)
	}
	if len(changes) == 0 {
		if err := verify(); err != nil {
			return errors.Join(err, tx.txn.Rollback(context.WithoutCancel(ctx)))
		}
		return nil
	}
	return tx.txn.ApplyChanges(ctx, roots, changes, verify)
}

// promoteChanges states byte plans as the transaction's target changes.
func promoteChanges(promote PromoteRoots, task *api.WorkerTask, plans []promoteMutation) (map[string]string, []checkpoint.PlannedChange, error) {
	roots := map[string]string{}
	changes := make([]checkpoint.PlannedChange, 0, len(plans))
	for _, plan := range plans {
		if plan.noop {
			continue
		}
		if plan.notFile {
			return nil, nil, fmt.Errorf("%q is a folder or a link, which this result cannot land by a choice", plan.path)
		}
		path, rootDir, err := promote.qualifiedTarget(task, plan.path)
		if err != nil {
			return nil, nil, err
		}
		roots[path.RootID] = rootDir
		change := checkpoint.PlannedChange{Path: path, Action: checkpoint.ActionDelete}
		if plan.targetExists {
			change.Action, change.MergedBytes = checkpoint.ActionWriteRegular, plan.target
			if change.MergedBytes == nil {
				change.MergedBytes = []byte{}
			}
			change.Mode = plan.originalMode.Perm()
			if plan.live != nil {
				change.Mode = plan.live.mode.Perm()
				change.Xattrs = plan.live.project.attrs
			}
		}
		changes = append(changes, change)
	}
	return roots, changes, nil
}

// qualifiedTarget names a promote path as a transaction target in its source root.
func (p PromoteRoots) qualifiedTarget(task *api.WorkerTask, path string) (layeredfs.QualifiedPath, string, error) {
	id, err := p.locateIdentity(task, path)
	if err != nil {
		return layeredfs.QualifiedPath{}, "", err
	}
	rootDir := task.WorkspacePath
	if len(p.Roots) > 1 {
		rootDir = id.Root.Path
	}
	rootDir, err = filepath.Abs(rootDir)
	if err != nil {
		return layeredfs.QualifiedPath{}, "", err
	}
	return layeredfs.QualifiedPath{RootID: "promote-" + contentSHA256([]byte(rootDir))[:12], Rel: filepath.FromSlash(id.ScopeRel)}, rootDir, nil
}

// verifyPromoteOriginals refuses plans whose project file is not the one they were made from.
func verifyPromoteOriginals(ctx context.Context, promote PromoteRoots, task *api.WorkerTask, plans []promoteMutation) error {
	for _, plan := range plans {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if plan.notFile {
			continue
		}
		if err := verifyPromoteOriginal(promote, task, plan); err != nil {
			return err
		}
	}
	return nil
}

func verifyPromoteOriginal(promote PromoteRoots, task *api.WorkerTask, plan promoteMutation) error {
	identity, err := promote.locateIdentity(task, plan.path)
	if err != nil {
		return err
	}
	if plan.live != nil && plan.live.entryOnly {
		project, err := promote.observeProjectEntry(task, identity)
		if err != nil {
			return err
		}
		worker, err := observePromoteEntry(promote.BranchRoot, identity.Branch)
		if err != nil {
			return err
		}
		if !plan.live.workerEntry.matches(worker) || !plan.live.projectEntry.matches(project) {
			return fmt.Errorf("file changed while promoting %q", plan.path)
		}
		return nil
	}
	project, err := promote.observeProject(task, identity)
	if err != nil {
		return err
	}
	if plan.live != nil {
		worker, err := observePromoteFile(promote.BranchRoot, identity.Branch)
		if err != nil {
			return err
		}
		if !plan.live.worker.matches(worker) || !plan.live.project.matches(project) {
			return fmt.Errorf("file changed while promoting %q", plan.path)
		}
		return nil
	}
	if !promoteStateMatches(project.exists, project.mode, project.content, plan.originalExists, plan.originalMode, contentSHA256(plan.original)) {
		return fmt.Errorf("primary changed while promoting %q", plan.path)
	}
	return nil
}

// verifyPromoteWorker re-checks the worker side of every live path right before settlement.
func verifyPromoteWorker(ctx context.Context, promote PromoteRoots, task *api.WorkerTask, plans []promoteMutation) error {
	for _, plan := range plans {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if plan.live == nil {
			continue
		}
		identity, err := promote.locateIdentity(task, plan.path)
		if err != nil {
			return err
		}
		if plan.live.entryOnly {
			worker, err := observePromoteEntry(promote.BranchRoot, identity.Branch)
			if err != nil {
				return err
			}
			if !plan.live.workerEntry.matches(worker) {
				return fmt.Errorf("file changed while promoting %q", plan.path)
			}
			continue
		}
		worker, err := observePromoteFile(promote.BranchRoot, identity.Branch)
		if err != nil {
			return err
		}
		if !plan.live.worker.matches(worker) {
			return fmt.Errorf("file changed while promoting %q", plan.path)
		}
	}
	return nil
}

func (tx *promoteTransaction) rollback(ctx context.Context) error { return tx.txn.Rollback(ctx) }

func (tx *promoteTransaction) close() error { return tx.txn.Commit() }

// recoverPromoteTransaction settles what a crash left for this job: a journal the shipped build wrote,
// and the current transaction. Each restores the original target.
func recoverPromoteTransaction(ctx context.Context, dataDir, jobID string, promote PromoteRoots, task *api.WorkerTask) (bool, error) {
	shipped, err := recoverShippedPromoteJournal(dataDir, jobID, promote, task)
	if err != nil {
		return shipped, err
	}
	found, err := checkpoint.RecoverTransaction(ctx, checkpoint.TransactionConfig{
		Dir:                   promoteTransactionDir(dataDir, jobID),
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(task, promote.Roots),
	})
	return shipped || found, err
}

// inspectPromoteTransaction reports, for both kinds of journal, what a crash
// left for this job. It changes nothing.
func inspectPromoteTransaction(dataDir, jobID string, promote PromoteRoots, task *api.WorkerTask) checkpoint.TransactionRemains {
	shipped := inspectShippedPromoteJournal(dataDir, jobID, promote, task)
	current := checkpoint.InspectTransaction(checkpoint.TransactionConfig{
		Dir:                   promoteTransactionDir(dataDir, jobID),
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(task, promote.Roots),
	})
	return checkpoint.TransactionRemains{
		Blocked: errors.Join(shipped.Blocked, current.Blocked),
		Changed: projectroot.UnionPaths(shipped.Changed, current.Changed),
	}
}

// removePromoteRecords drops the journals of a job whose end is recorded.
func removePromoteRecords(dataDir, jobID string) error {
	return errors.Join(
		checkpoint.RemoveTransactionRecord(promoteTransactionDir(dataDir, jobID)),
		removeShippedPromoteJournal(shippedPromoteJournalPath(dataDir, jobID)),
	)
}

func promoteStateMatches(exists bool, mode os.FileMode, content []byte, wantExists bool, wantMode os.FileMode, wantSHA string) bool {
	if exists != wantExists {
		return false
	}
	if !exists {
		return true
	}
	return mode.Perm() == wantMode.Perm() && contentSHA256(content) == wantSHA
}

func contentSHA256(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}
