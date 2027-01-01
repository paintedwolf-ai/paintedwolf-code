package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitexec"
)

// prepareRefs records each root's ref undo. Only the built-in namespaced importer runs, because its
// refs can be restored by compare-and-swap.
func (txn *Transaction) prepareRefs(ctx context.Context, m Manifest, targetRoots map[string]string, primaryID string) ([]refUndo, error) {
	if !m.PrivateGit.HasRefs() {
		return nil, nil
	}
	if err := ValidateGitRefSegment(m.WorkerID, "worker"); err != nil {
		return nil, err
	}
	if err := ValidateGitRefSegment(m.CheckpointID, "checkpoint"); err != nil {
		return nil, err
	}
	targets, err := m.PrivateGit.refTargets(ctx, targetRoots, primaryID)
	if err != nil {
		return nil, err
	}
	var undo []refUndo
	for _, target := range targets {
		if target.objectsKey == "" {
			txn.journal.Checkpoint.PrimaryRootID = primaryID
		}
		refs, err := txn.rootRefUndo(ctx, m, target)
		if err != nil {
			return nil, err
		}
		undo = append(undo, refs...)
	}
	return undo, nil
}

func (txn *Transaction) rootRefUndo(ctx context.Context, m Manifest, target gitRefTarget) ([]refUndo, error) {
	key := target.targetKey
	gitDir, common, err := txn.resolveRootGitDirs(target)
	if err != nil {
		return nil, err
	}
	if err := recordRootGitDirIdentity(&txn.journal, key, gitDir, common); err != nil {
		return nil, err
	}
	req := rootRefImport{workerID: m.WorkerID, checkpointID: m.CheckpointID, refs: target.refs, priorLandedRefs: target.priorLandedRefs}
	_, writes, err := req.plan(ctx)
	if err != nil {
		return nil, err
	}
	packed := loadPackedRefsMap(common, gitDir)
	var refs []refUndo
	for _, w := range writes {
		old := resolveExistingGitRefWithPacked(common, gitDir, w.dstRef, packed)
		if !validRefTransition(old, w.oid, w.expectedPriorOID) {
			return nil, ErrCheckpointRefConflict
		}
		refs = append(refs, refUndo{RootID: key, Name: w.dstRef, Before: old, After: w.oid})
	}
	return refs, nil
}

// rollbackRefs restores the refs of each repository.
func (txn *Transaction) rollbackRefs(ctx context.Context, refs []refUndo) error {
	for start := 0; start < len(refs); {
		end := start
		for end < len(refs) && refs[end].RootID == refs[start].RootID {
			end++
		}
		if err := txn.rollbackRootRefs(ctx, refs[start].RootID, refs[start:end]); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (txn *Transaction) rollbackRootRefs(ctx context.Context, key string, refs []refUndo) error {
	rootID, rel, err := SplitRepositoryKey(key)
	if err != nil {
		return err
	}
	rootDir := txn.targets.roots[rootID]
	repoRoot, found, err := repositoryFolder(rootDir, rel)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: repository %q is gone", ErrCheckpointRefConflict, key)
	}
	gitDir, common, err := txn.verifyRecordedRootGitDirs(gitRefTarget{repoRoot: repoRoot, rootDir: rootDir, rootPath: rel, targetKey: key})
	if err != nil {
		return err
	}
	packed := loadPackedRefsMap(common, gitDir)
	var input strings.Builder
	for _, ref := range refs {
		if _, err := ValidateGitRefName(ref.Name); err != nil {
			return err
		}
		if !strings.HasPrefix(ref.Name, "refs/lycaon/") || !isHexOID(ref.After) || (ref.Before != "" && !isHexOID(ref.Before)) {
			return ErrInvalidManifest
		}
		current := resolveExistingGitRefWithPacked(common, gitDir, ref.Name, packed)
		if current == ref.Before {
			continue
		}
		if current != ref.After {
			return fmt.Errorf("%w: imported ref %s diverged", ErrCheckpointRefConflict, ref.Name)
		}
		if ref.Before == "" {
			fmt.Fprintf(&input, "delete %s %s\n", ref.Name, ref.After)
		} else {
			fmt.Fprintf(&input, "update %s %s %s\n", ref.Name, ref.Before, ref.After)
		}
	}
	if input.Len() == 0 {
		return nil
	}
	output, code, err := gitexec.Run(ctx, repoRoot, []string{"--git-dir=" + common, "update-ref", "--stdin"}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: []byte(input.String())})
	if err != nil || code != 0 {
		return errors.Join(err, fmt.Errorf("%w: rollback refs failed (exit %d): %s", ErrCheckpointRefConflict, code, strings.TrimSpace(string(output))))
	}
	return nil
}

func (txn *Transaction) resolveRootGitDirs(target gitRefTarget) (string, string, error) {
	rootID, _, _ := strings.Cut(target.targetKey, "/")
	dir := target.repoRoot
	auth, linked := txn.cfg.AuthorizedRootGitDirs[rootID]
	if target.rootPath != "." {
		// A submodule keeps its repository in the one around it.
		allowed := append([]string{target.rootDir}, txn.cfg.AuthorizedGitDirs...)
		if linked {
			allowed = append(allowed, auth.GitDir, auth.CommonDir)
		}
		return ResolveGitDirs(dir, allowed...)
	}
	if linked {
		gitDir, common, err := ResolveGitDirs(dir, auth.GitDir, auth.CommonDir)
		if err != nil {
			return "", "", err
		}
		if !sameCanonicalPath(gitDir, auth.GitDir) || !sameCanonicalPath(common, auth.CommonDir) {
			return "", "", fmt.Errorf("%w: gitdir=%s commondir=%s", ErrUnauthorizedGitDir, gitDir, common)
		}
		return gitDir, common, nil
	}
	return ResolveGitDirs(dir, txn.cfg.AuthorizedGitDirs...)
}

func recordRootGitDirIdentity(journal *transactionJournal, key, gitDir, common string) error {
	ident, err := captureGitDirIdentity(gitDir, common)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnauthorizedGitDir, err)
	}
	if journal.GitDirs == nil {
		journal.GitDirs = map[string]gitDirIdentity{}
	}
	if existing, ok := journal.GitDirs[key]; ok && !sameGitDirIdentity(ident, existing) {
		return fmt.Errorf("%w: git metadata changed for %q", ErrUnauthorizedGitDir, key)
	}
	journal.GitDirs[key] = ident
	return nil
}

func (txn *Transaction) verifyRecordedRootGitDirs(target gitRefTarget) (string, string, error) {
	gitDir, common, err := txn.resolveRootGitDirs(target)
	if err != nil {
		return "", "", err
	}
	if recorded, ok := txn.journal.GitDirs[target.targetKey]; ok {
		live, err := captureGitDirIdentity(gitDir, common)
		if err != nil {
			return "", "", fmt.Errorf("%w: %w", ErrUnauthorizedGitDir, err)
		}
		if !sameGitDirIdentity(live, recorded) {
			return "", "", fmt.Errorf("%w: git metadata changed for %q", ErrUnauthorizedGitDir, target.targetKey)
		}
	}
	return gitDir, common, nil
}

func captureGitDirIdentity(gitDir, common string) (gitDirIdentity, error) {
	canonGit, err := canonicalDirPath(gitDir)
	if err != nil {
		return gitDirIdentity{}, err
	}
	canonCommon, err := canonicalDirPath(common)
	if err != nil {
		return gitDirIdentity{}, err
	}
	gitIdent, err := fspath.EntryIdentity(canonGit)
	if err != nil {
		return gitDirIdentity{}, err
	}
	commonIdent, err := fspath.EntryIdentity(canonCommon)
	if err != nil {
		return gitDirIdentity{}, err
	}
	return gitDirIdentity{
		GitDir:         canonGit,
		GitIdentity:    gitIdent,
		CommonDir:      canonCommon,
		CommonIdentity: commonIdent,
	}, nil
}

func sameGitDirIdentity(live, recorded gitDirIdentity) bool {
	return sameCanonicalPath(live.GitDir, recorded.GitDir) &&
		fspath.SameEntryAcrossRestart(recorded.GitIdentity, live.GitIdentity) &&
		sameCanonicalPath(live.CommonDir, recorded.CommonDir) &&
		fspath.SameEntryAcrossRestart(recorded.CommonIdentity, live.CommonIdentity)
}

func sameCanonicalPath(a, b string) bool {
	ca, errA := canonicalDirPath(a)
	cb, errB := canonicalDirPath(b)
	return errA == nil && errB == nil && ca == cb
}

func canonicalDirPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", ErrUnauthorizedGitDir
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(realPath), nil
}

// bindPriorRefs rebuilds the allowable previous tips for apply and recovery.
// Only committed imports on this lane and into this root authorize an advance.
// The transaction is named for the published child even for a composed preview.
func (s *Store) bindPriorRefs(m *Manifest, targets map[string]rootIdentity, primary string) error {
	if len(m.ParentCheckpoints) == 0 {
		return nil
	}
	chain, err := s.loadLaneCheckpointChain(m.ParentCheckpoints[0], m.WorkerID)
	if err != nil {
		return err
	}
	for _, parent := range chain {
		if parent.ProjectID != m.ProjectID || parent.CheckpointID == m.CheckpointID {
			return ErrOwnershipMismatch
		}
		id := "tx-" + parent.CheckpointID
		rec, found, err := s.LoadPromotionRecord(id)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if rec.TransactionID != id || rec.State != PromotionStateApplied {
			return ErrInvalidManifest
		}
		if rec.RefImportStatus != EffectCompleted {
			continue
		}
		if err := rec.bindRootRefs(targets, primary, "", m.WorkerID, m.PrivateGit.Refs, &m.PrivateGit.PriorLandedRefs); err != nil {
			return err
		}
		for key, root := range m.PrivateGit.Roots {
			rootID, _, err := SplitRepositoryKey(key)
			if err != nil {
				return err
			}
			if err := rec.bindRootRefs(targets, rootID, key+":", m.WorkerID, root.Refs, &root.PriorLandedRefs); err != nil {
				return err
			}
			m.PrivateGit.Roots[key] = root
		}
	}
	return nil
}

func (rec PromotionJournalRecord) bindRootRefs(targets map[string]rootIdentity, rootID, prefix, worker string, refs map[string]string, previous *map[string]string) error {
	dir := rec.TargetRoots[rootID]
	if dir == "" || dir != targets[rootID].Path {
		return nil
	}
	for name := range refs {
		suffix, err := ValidateGitRefName(name)
		if err != nil {
			return err
		}
		oid, ok := rec.ImportedRefs[prefix+"refs/lycaon/workers/"+worker+"/"+suffix]
		if !ok {
			continue
		}
		if !isHexOID(oid) || isAllZeroOID(oid) {
			return ErrInvalidManifest
		}
		if *previous == nil {
			*previous = make(map[string]string)
		}
		(*previous)[name] = oid
	}
	return nil
}
