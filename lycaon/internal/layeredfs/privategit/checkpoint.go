package privategit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// HeldGitState is what one view's repository named at one moment. Its objects are kept by Retain.
type HeldGitState struct {
	m            *Manager
	view         *managedView
	repo         *openedRepo
	checkpointID string
	state        checkpointedRepo
	named        namedObjects
}

// ReadCheckpointGitState reads HEAD, refs, deleted refs, tags and stashes of a view's repository at repoRel. A caller
// that holds the view reads them as of the files it captures under the same hold. Keeping the objects
// takes longer than a view may be held, and Git never changes an object, so Retain does that afterwards.
func (m *Manager) ReadCheckpointGitState(ctx context.Context, viewID, repoRel, checkpointID string) (*HeldGitState, error) {
	if strings.TrimSpace(checkpointID) == "" {
		return nil, fmt.Errorf("privategit: checkpointID is required")
	}
	repoRel = cleanSlashRel(repoRel)
	view, err := getManagedView(m, viewID)
	if err != nil {
		return nil, err
	}
	if view.core != nil {
		tok, bErr := view.core.BeginCheckpointBarrier(ctx)
		if bErr == nil {
			defer func() { _ = view.core.EndCheckpointBarrier(tok) }()
		} else if !errors.Is(bErr, layeredfs.ErrBarrierActive) {
			return nil, bErr
		}
	}
	if err := syncViewGitOverlay(view); err != nil {
		return nil, err
	}
	ready, err := view.readyRepositories()
	if err != nil {
		return nil, err
	}
	repo, found := ready[repoRel]
	if !found {
		return nil, layeredfs.ErrGitPending
	}
	opened, err := openViewRepo(m, view, repo.privateGitDir)
	if err != nil {
		return nil, err
	}
	state, named, err := opened.checkpointState()
	if err != nil {
		opened.close()
		return nil, err
	}
	for initRef := range repo.initialRefs {
		if _, exists := state.refs[initRef]; !exists {
			state.DeletedRefs = append(state.DeletedRefs, initRef)
		}
	}
	sort.Strings(state.DeletedRefs)
	state.InitialRefs = maps.Clone(repo.initialRefs)
	state.ViewID, state.RepoRel, state.WorkerID, state.CheckpointID = viewID, repoRel, view.workerID, checkpointID
	// The project keeps the refs it gave, and restoring the checkpoint takes those from there.
	state.Refs, state.Tags = refsBeyond(state.Refs, repo.initialRefs), refsBeyond(state.Tags, repo.initialRefs)
	if state.HeadSymbolic != "" && state.HeadOID != "" {
		state.Refs[state.HeadSymbolic] = state.HeadOID
	}
	return &HeldGitState{m: m, view: view, repo: opened, checkpointID: checkpointID, state: state, named: named}, nil
}

// Close gives up the repository. It may follow Retain.
func (h *HeldGitState) Close() { h.repo.close() }

// Retain imports the objects the state names into the engine's object store under the checkpoint's lease.
func (h *HeldGitState) Retain(ctx context.Context) (*CheckpointGitState, error) {
	if h.m.cfg.FailObjectRetentionHook != nil {
		if err := h.m.cfg.FailObjectRetentionHook(h.state.ViewID, h.state.RepoRel); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorruptObjectStore, err)
		}
	}
	leaseID, reachable, err := h.m.keepNamed(ctx, h.view, h.state.RepoRel, h.repo, h.named, h.checkpointID)
	if err != nil {
		return nil, err
	}
	if len(h.named.index) > 0 {
		entries, err := readIndexEntries(ctx, h.m.store.ObjectsDir(), h.named.index)
		if err != nil {
			return nil, err
		}
		h.state.StagedIndex = entries
		h.state.StagedIndexSet = true
	}
	h.state.Artifact = CheckpointGitArtifacts{LeaseID: leaseID, ReachableOIDs: reachable}
	return &h.state.CheckpointGitState, nil
}

// CaptureCheckpointGitState reads the repository of a view's root and keeps the objects it names.
func (m *Manager) CaptureCheckpointGitState(ctx context.Context, viewID, checkpointID string) (*CheckpointGitState, error) {
	view, err := getManagedView(m, viewID)
	if err != nil {
		return nil, err
	}
	if err := ensureViewRepoInitialized(ctx, m, view, "."); err != nil {
		return nil, err
	}
	held, err := m.ReadCheckpointGitState(ctx, viewID, ".", checkpointID)
	if err != nil {
		return nil, err
	}
	defer held.Close()
	return held.Retain(ctx)
}

// VerifyCheckpointHistory verifies that all objects referenced by a retained checkpoint
// remain intact and reachable in the engine-retained object store even if the source
// view was released or the trunk ran `git gc --prune=now`.
func (m *Manager) VerifyCheckpointHistory(ctx context.Context, cp *CheckpointGitState) error {
	if cp == nil {
		return fmt.Errorf("privategit: checkpoint is nil")
	}
	var tips []string
	if cp.HeadOID != "" {
		tips = append(tips, cp.HeadOID)
	}
	for _, oid := range cp.Refs {
		tips = append(tips, oid)
	}
	for _, oid := range cp.Tags {
		tips = append(tips, oid)
	}
	for _, st := range cp.Stashes {
		tips = append(tips, st.OID)
	}
	_, err := verifyStoreConnectivity(ctx, m.store.ObjectsDir(), tips)
	return err
}

func isValidGitRefName(refName string) bool {
	if !strings.HasPrefix(refName, "refs/") || strings.HasSuffix(refName, "/") {
		return false
	}
	if strings.ContainsAny(refName, "\\\x00\r\n") {
		return false
	}
	for _, seg := range strings.Split(refName, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// checkpointedRepo is what a checkpoint records of the repository, with every ref by name.
type checkpointedRepo struct {
	CheckpointGitState
	refs map[string]string
}

// checkpointState reads the repository without starting a process.
func (r *openedRepo) checkpointState() (checkpointedRepo, namedObjects, error) {
	named, err := r.namedObjects()
	if err != nil {
		return checkpointedRepo{}, namedObjects{}, err
	}
	refs, head := named.refs, named.head
	stashes, err := r.stashEntries(refs)
	if err != nil {
		return checkpointedRepo{}, namedObjects{}, err
	}
	for _, stash := range stashes {
		named.stashes = append(named.stashes, stash.OID)
	}
	state := checkpointedRepo{refs: refs, CheckpointGitState: CheckpointGitState{
		HeadSymbolic: head.symbolic, HeadOID: head.oid, DetachedHead: head.symbolic == "",
		Refs: make(map[string]string), Tags: make(map[string]string), Stashes: stashes,
	}}
	for ref, oid := range refs {
		switch {
		case strings.HasPrefix(ref, "refs/tags/"):
			state.Tags[ref] = oid
		case !strings.HasPrefix(ref, "refs/stash"):
			state.Refs[ref] = oid
		}
	}
	return state, named, nil
}

// repoHead is a repository's HEAD: the commit it reaches, and the branch it names unless detached.
// oid is empty while the branch has no commit.
type repoHead struct {
	symbolic, oid string
}

func (r *openedRepo) head() (repoHead, error) {
	raw, _, err := readBoundedRegularFromRoot(r.root, "HEAD", gitrepo.MaxRefBytes)
	if err != nil {
		return repoHead{}, err
	}
	content := strings.TrimSpace(string(raw))
	if target, symbolic := strings.CutPrefix(content, "ref:"); symbolic {
		branch := strings.TrimSpace(target)
		oid, err := r.resolveRef(branch, 0)
		return repoHead{symbolic: branch, oid: oid}, err
	}
	if len(content) == 40 && isHexString(content) {
		return repoHead{oid: strings.ToLower(content)}, nil
	}
	return repoHead{}, fmt.Errorf("%w: invalid HEAD %q", ErrCorruptObjectStore, content)
}

func (r *openedRepo) resolveRef(refName string, depth int) (string, error) {
	if depth > maxSymrefDepth {
		return "", fmt.Errorf("%w: symbolic ref depth exceeded for %q", ErrUnauthorizedGitTarget, refName)
	}
	if !isValidGitRefName(refName) {
		return "", fmt.Errorf("%w: invalid ref name %q", ErrUnauthorizedGitTarget, refName)
	}
	raw, _, err := readBoundedRegularFromRoot(r.root, filepath.FromSlash(refName), gitrepo.MaxRefBytes)
	if err == nil {
		val := strings.TrimSpace(string(raw))
		if len(val) == 40 && isHexString(val) {
			return strings.ToLower(val), nil
		}
		if strings.HasPrefix(val, "ref:") {
			next := strings.TrimSpace(strings.TrimPrefix(val, "ref:"))
			return r.resolveRef(next, depth+1)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	packed, _, pErr := readBoundedRegularFromRoot(r.root, "packed-refs", maxGitMetadataBytes)
	if pErr == nil {
		for _, line := range strings.Split(string(packed), "\n") {
			fields := strings.Fields(strings.TrimSpace(line))
			if len(fields) >= 2 && fields[1] == refName && len(fields[0]) == 40 && isHexString(fields[0]) {
				return strings.ToLower(fields[0]), nil
			}
		}
	} else if !errors.Is(pErr, os.ErrNotExist) {
		return "", pErr
	}
	return "", nil
}

// stashEntries lists the stash's reflog, newest first.
func (r *openedRepo) stashEntries(refs map[string]string) ([]StashEntry, error) {
	oid := refs["refs/stash"]
	if oid == "" {
		return nil, nil
	}
	raw, _, err := readBoundedRegularFromRoot(r.root, filepath.FromSlash("logs/refs/stash"), maxGitMetadataBytes)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var stashes []StashEntry
	lines := strings.Split(string(raw), "\n")
	for _, line := range slices.Backward(lines) {
		change, message, _ := strings.Cut(line, "\t")
		fields := strings.Fields(change)
		if len(fields) < 2 || len(fields[1]) != 40 || !isHexString(fields[1]) {
			continue
		}
		if message = strings.TrimSpace(message); message == "" {
			message = "stash"
		}
		stashes = append(stashes, StashEntry{Ref: fmt.Sprintf("stash@{%d}", len(stashes)), OID: strings.ToLower(fields[1]), Message: message})
	}
	if len(stashes) == 0 {
		return []StashEntry{{Ref: "stash@{0}", OID: oid, Message: "stash"}}, nil
	}
	return stashes, nil
}

// ExportCheckpointObjects packs the objects a checkpoint's refs add beyond what the destination holds
// into dst, so promotion can publish them without the private repository.
func (m *Manager) ExportCheckpointObjects(ctx context.Context, viewID string, state *CheckpointGitState, dst string) error {
	view, err := getManagedView(m, viewID)
	if err != nil {
		return err
	}
	repoRel := cleanSlashRel(state.RepoRel)
	if err := ensureViewRepoInitialized(ctx, m, view, repoRel); err != nil {
		return err
	}
	if err := syncViewGitOverlay(view); err != nil {
		return err
	}
	view.mu.Lock()
	repo := view.repos[repoRel]
	view.mu.Unlock()
	if repo == nil {
		return layeredfs.ErrGitPending
	}
	var revisions strings.Builder
	addTips := func(oids map[string]string) {
		for _, oid := range oids {
			fmt.Fprintln(&revisions, oid)
		}
	}
	addTips(state.Refs)
	addTips(state.Tags)
	if state.HeadOID != "" {
		fmt.Fprintln(&revisions, state.HeadOID)
	}
	for _, stash := range state.Stashes {
		fmt.Fprintln(&revisions, stash.OID)
	}
	if revisions.Len() == 0 {
		return nil
	}
	// Capturing the checkpoint retained every object it names.
	check, err := newCheckRepo(m.store.ObjectsDir())
	if err != nil {
		return err
	}
	defer check.close()
	boundary := exportBoundary(ctx, filepath.Join(view.trunkDir, filepath.FromSlash(repoRel)), check, repo.proven)
	for _, oid := range boundary {
		fmt.Fprintf(&revisions, "^%s\n", oid)
	}
	view.mu.Lock()
	repo.proven = boundary
	view.mu.Unlock()
	args := []string{"pack-objects", "--revs", "--quiet", filepath.Join(check.dir, "objects", "pack", "pack")}
	if err := check.run(ctx, args, gitexec.Opts{Input: []byte(revisions.String())}, io.Discard); err != nil {
		return fmt.Errorf("privategit: export checkpoint objects: %w", err)
	}
	if err := check.movePacks(filepath.Join(dst, "pack")); err != nil {
		return fmt.Errorf("privategit: export checkpoint objects: %w", err)
	}
	return nil
}

// exportBoundary is what the destination already holds: its current ref tips that the retained
// objects include. History the destination has since deleted travels with the checkpoint. A
// destination that cannot be read proves no history is already present. proven is the boundary of an earlier
// export, which is not listed again while the destination still names it.
func exportBoundary(ctx context.Context, repository string, check *checkRepo, proven []string) []string {
	// Without a repository of its own, Git would answer for the one around it.
	if _, err := os.Lstat(filepath.Join(repository, ".git")); err != nil {
		return nil
	}
	named := make(map[string]struct{})
	_, code, err := gitexec.RunLines(ctx, repository, []string{"for-each-ref", "--format=%(objectname)"}, gitexec.Opts{Profile: gitexec.ProfileHermetic}, func(line []byte) error {
		if oid := strings.TrimSpace(string(line)); isHexString(oid) {
			named[oid] = struct{}{}
		}
		return nil
	})
	if err != nil || code != 0 || len(named) == 0 {
		return nil
	}
	present, err := check.present(ctx, slices.Sorted(maps.Keys(named)))
	if err != nil || len(present) == 0 {
		return nil
	}
	boundary := slices.Sorted(maps.Keys(present))
	var query bytes.Buffer
	listed := tipSet(proven)
	for _, oid := range boundary {
		if _, known := listed[oid]; !known {
			query.WriteString(oid + "\n")
		}
	}
	if query.Len() == 0 {
		return boundary
	}
	for _, oid := range proven {
		if present[oid] {
			query.WriteString("^" + oid + "\n")
		}
	}
	// A readable tip alone does not prove that the destination still
	// holds the trees and commits the pack would omit with it.
	_, code, err = gitexec.RunTo(ctx, repository,
		[]string{"rev-list", "--objects", "--no-object-names", "--missing=error", "--stdin"},
		gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: query.Bytes()}, io.Discard)
	if err != nil || code != 0 {
		return nil
	}
	return boundary
}
