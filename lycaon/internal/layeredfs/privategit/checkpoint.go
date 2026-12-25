package privategit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// LiveGitState is a read-only snapshot of a managed view's private Git refs,
// HEAD, and index digest, used to detect commit-only rounds without importing
// objects or recording a checkpoint lease.
type LiveGitState struct {
	HeadRef            string
	Refs               map[string]string
	IndexDigest        string
	ChangedFromInitial bool
}

// InspectGitState reads the current private Git state for viewID without
// mutating the retained object store. ok is false if the view has no
// initialized private repository.
func (m *Manager) InspectGitState(ctx context.Context, viewID string) (LiveGitState, bool, error) {
	view, err := getManagedView(m, viewID)
	if err != nil {
		return LiveGitState{}, false, nil //nolint:nilerr // An unmanaged view has no initialized private repository.
	}
	view.mu.Lock()
	repo := view.repos["."]
	if repo == nil {
		lookup, err := establishedRepoLocked(m, view, ".") //nolint:contextcheck // Hydration checks durable local metadata synchronously.
		if err != nil {
			view.mu.Unlock()
			return LiveGitState{}, false, err
		}
		if lookup.established {
			repo = view.repos["."]
		}
	}
	if repo == nil || repo.metrics.State != StateReady || repo.privateGitDir == "" {
		view.mu.Unlock()
		return LiveGitState{}, false, nil
	}
	privGitDir := repo.privateGitDir
	initialHead := repo.initialHeadOID
	initialRefs := maps.Clone(repo.initialRefs)
	view.mu.Unlock()

	if err := syncViewGitOverlay(view); err != nil {
		return LiveGitState{}, true, err
	}
	headSym, headOID, _, err := resolveHeadState(privGitDir)
	if err != nil {
		return LiveGitState{}, true, err
	}
	_, currentRefs, idxDigest, err := collectCapturedRefAndIndexOIDs(ctx, privGitDir)
	if err != nil {
		return LiveGitState{}, true, err
	}
	branches := filterBranchRefs(currentRefs)
	headRef := headSym
	if headRef == "" {
		headRef = headOID
	}
	// A durable record written before initial refs were kept has no starting ref
	// map, so its refs cannot show a change; HEAD and the stash still can.
	changed := headOID != initialHead ||
		(len(initialRefs) > 0 && !maps.Equal(currentRefs, initialRefs)) ||
		resolveRefInGitDir(privGitDir, "refs/stash") != ""
	return LiveGitState{
		HeadRef:            headRef,
		Refs:               branches,
		IndexDigest:        idxDigest,
		ChangedFromInitial: changed,
	}, true, nil
}

func filterBranchRefs(all map[string]string) map[string]string {
	branches := make(map[string]string)
	for ref, oid := range all {
		if strings.HasPrefix(ref, "refs/tags/") || strings.HasPrefix(ref, "refs/stash") {
			continue
		}
		branches[ref] = oid
	}
	return branches
}

// CaptureCheckpointGitState captures a coherent CheckpointGitState (HEAD, detached HEAD,
// refs, deleted refs, tags, stashes, index, config) and imports any new private objects
// into the engine-retained object store under a checkpoint lease.
func (m *Manager) CaptureCheckpointGitState(
	ctx context.Context,
	viewID, checkpointID string,
) (*CheckpointGitState, error) {
	return captureCheckpointGitState(ctx, m, viewID, checkpointID)
}

func captureCheckpointGitState(
	ctx context.Context,
	m *Manager,
	viewID, checkpointID string,
) (*CheckpointGitState, error) {
	if strings.TrimSpace(checkpointID) == "" {
		return nil, fmt.Errorf("privategit: checkpointID is required")
	}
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

	if err := ensureViewRepoInitialized(ctx, m, view, "."); err != nil {
		return nil, err
	}
	if err := syncViewGitOverlay(view); err != nil {
		return nil, err
	}

	view.mu.Lock()
	repo := view.repos["."]
	workerID := view.workerID
	subHeads := make(map[string]string)
	var subErr error
	for rel, sr := range view.repos {
		if rel != "." && sr != nil && sr.privateGitDir != "" {
			if _, hOID, _, hErr := resolveHeadState(sr.privateGitDir); hErr != nil {
				subErr = hErr
				break
			} else if hOID != "" {
				subHeads[rel] = hOID
			}
		}
	}
	view.mu.Unlock()
	if subErr != nil {
		return nil, subErr
	}
	if repo == nil {
		return nil, layeredfs.ErrGitPending
	}
	if m.cfg.FailObjectRetentionHook != nil {
		if err := m.cfg.FailObjectRetentionHook(viewID, "."); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorruptObjectStore, err)
		}
	}

	headSym, headOID, detached, err := resolveHeadState(repo.privateGitDir)
	if err != nil {
		return nil, err
	}

	tipOIDs, currentRefs, idxDigest, err := collectCapturedRefAndIndexOIDs(ctx, repo.privateGitDir)
	if err != nil {
		return nil, err
	}
	stashes, err := collectStashEntries(ctx, repo.worktreeDir, repo.privateGitDir)
	if err != nil {
		return nil, err
	}
	for _, st := range stashes {
		tipOIDs = append(tipOIDs, st.OID)
	}
	if headOID != "" {
		tipOIDs = append(tipOIDs, headOID)
	}

	idxBytes, idxErr := readBoundedRegularFromDir(repo.privateGitDir, "index", maxGitIndexBytes)
	if idxErr != nil && !errors.Is(idxErr, os.ErrNotExist) {
		return nil, idxErr
	}
	cfgBytes, cfgErr := readBoundedRegularFromDir(repo.privateGitDir, "config", maxGitMetadataBytes)
	if cfgErr != nil && !errors.Is(cfgErr, os.ErrNotExist) {
		return nil, cfgErr
	}

	privObjDir := filepath.Join(repo.privateGitDir, "objects")
	impMetrics, reachableOIDs, err := m.store.ImportRepositoryObjects(ctx, []string{privObjDir}, tipOIDs)
	if err != nil {
		return nil, err
	}
	leaseID, err := m.store.RetainForCheckpoint(checkpointID, reachableOIDs)
	if err != nil {
		return nil, err
	}

	branches := make(map[string]string)
	tags := make(map[string]string)
	for ref, oid := range currentRefs {
		switch {
		case strings.HasPrefix(ref, "refs/tags/"):
			tags[ref] = oid
		case strings.HasPrefix(ref, "refs/stash"):
			continue
		default:
			branches[ref] = oid
		}
	}

	var deletedRefs []string
	for initRef := range repo.initialRefs {
		if _, exists := currentRefs[initRef]; !exists {
			deletedRefs = append(deletedRefs, initRef)
		}
	}
	sort.Strings(deletedRefs)

	initCopy := make(map[string]string, len(repo.initialRefs))
	for k, v := range repo.initialRefs {
		initCopy[k] = v
	}

	cp := &CheckpointGitState{
		ViewID:       viewID,
		WorkerID:     workerID,
		CheckpointID: checkpointID,
		HeadSymbolic: headSym,
		HeadOID:      headOID,
		DetachedHead: detached,
		Refs:         branches,
		InitialRefs:  initCopy,
		DeletedRefs:  deletedRefs,
		Tags:         tags,
		Stashes:      stashes,
		IndexDigest:  idxDigest,
		Artifact: CheckpointGitArtifacts{
			IndexBytes:      idxBytes,
			ConfigBytes:     cfgBytes,
			LeaseID:         leaseID,
			ReachableOIDs:   reachableOIDs,
			ImportedObjects: impMetrics.ObjectsImported + impMetrics.ObjectsReused,
			SubmoduleHeads:  subHeads,
		},
	}

	m.mu.Lock()
	m.checkpoints[checkpointID] = cp
	m.mu.Unlock()
	return cp, nil
}

// HasDivergence reports whether the primary or any secondary root repository
// for viewID (the repositories that checkpoint publication and landing import)
// has diverged from its initial state (for example, a commit-only round that
// did not modify working-tree files).
func (m *Manager) HasDivergence(ctx context.Context, viewID string) (bool, error) {
	if diverged, err := m.viewHasDivergence(ctx, viewID); err != nil || diverged {
		return diverged, err
	}
	for _, secondary := range m.SecondaryViews(viewID) {
		if diverged, err := m.viewHasDivergence(ctx, secondary); err != nil || diverged {
			return diverged, err
		}
	}
	return false, nil
}

// RecordInitialState snapshots the current HEAD and refs of viewID (and any
// secondary root views) as the starting baseline in memory and in the durable
// repository records. Stacked worker preparation calls this after applying the
// parent's private Git snapshot so inherited parent commits do not count as
// divergence made by the child.
func (m *Manager) RecordInitialState(ctx context.Context, viewID string) error {
	if err := m.recordViewInitialState(ctx, viewID); err != nil {
		return err
	}
	for _, secondary := range m.SecondaryViews(viewID) {
		if err := m.recordViewInitialState(ctx, secondary); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) recordViewInitialState(ctx context.Context, viewID string) error {
	view, err := getManagedView(m, viewID)
	if err != nil {
		// An unmanaged view has no private git repository to baseline.
		return nil
	}
	if err := syncViewGitOverlay(view); err != nil {
		return err
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	repo := view.repos["."]
	if repo == nil || repo.metrics.State != StateReady || repo.privateGitDir == "" {
		return nil
	}
	_, headOID, _, err := resolveHeadState(repo.privateGitDir)
	if err != nil {
		return err
	}
	_, currentRefs, _, err := collectCapturedRefAndIndexOIDs(ctx, repo.privateGitDir)
	if err != nil {
		return err
	}
	repo.initialHeadOID = headOID
	repo.initialRefs = maps.Clone(currentRefs)
	return writeDurableRepoRecord(m, view, viewID, durableRepoRecord{
		RepoRel:        ".",
		Status:         repoStatusEstablished,
		PrivateGitDir:  repo.privateGitDir,
		LeaseID:        repo.leaseID,
		InitialHeadOID: headOID,
		InitialRefs:    currentRefs,
	})
}

func (m *Manager) viewHasDivergence(ctx context.Context, viewID string) (bool, error) {
	state, _, err := m.InspectGitState(ctx, viewID)
	return state.ChangedFromInitial, err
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

func resolveHeadState(gitDir string) (symbolic string, oid string, detached bool, err error) {
	root, err := os.OpenRoot(gitDir)
	if err != nil {
		return "", "", false, err
	}
	defer func() { _ = root.Close() }()

	raw, _, err := readBoundedRegularFromRoot(root, "HEAD", maxGitPointerBytes)
	if err != nil {
		return "", "", false, err
	}
	headStr := strings.TrimSpace(string(raw))
	if strings.HasPrefix(headStr, "ref:") {
		sym := strings.TrimSpace(strings.TrimPrefix(headStr, "ref:"))
		if !isValidGitRefName(sym) {
			return "", "", false, fmt.Errorf("%w: invalid symbolic HEAD ref %q", ErrUnauthorizedGitTarget, sym)
		}
		resolved, rErr := resolveRefInRoot(root, sym, 0)
		if rErr != nil {
			return "", "", false, rErr
		}
		return sym, resolved, false, nil
	}
	if len(headStr) == 40 && isHexString(headStr) {
		return "", strings.ToLower(headStr), true, nil
	}
	return "", "", false, fmt.Errorf("privategit: invalid HEAD %q", headStr)
}

func resolveRefInGitDir(gitDir, refName string) string {
	if !isValidGitRefName(refName) {
		return ""
	}
	root, err := os.OpenRoot(gitDir)
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()

	oid, err := resolveRefInRoot(root, refName, 0)
	if err != nil {
		return ""
	}
	return oid
}

func resolveRefInRoot(root *os.Root, refName string, depth int) (string, error) {
	if depth > maxSymrefDepth {
		return "", fmt.Errorf("%w: symbolic ref depth exceeded for %q", ErrUnauthorizedGitTarget, refName)
	}
	if !isValidGitRefName(refName) {
		return "", fmt.Errorf("%w: invalid ref name %q", ErrUnauthorizedGitTarget, refName)
	}
	raw, _, err := readBoundedRegularFromRoot(root, filepath.FromSlash(refName), maxGitPointerBytes)
	if err == nil {
		val := strings.TrimSpace(string(raw))
		if len(val) == 40 && isHexString(val) {
			return strings.ToLower(val), nil
		}
		if strings.HasPrefix(val, "ref:") {
			next := strings.TrimSpace(strings.TrimPrefix(val, "ref:"))
			return resolveRefInRoot(root, next, depth+1)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	packed, _, pErr := readBoundedRegularFromRoot(root, "packed-refs", maxGitMetadataBytes)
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

func collectStashEntries(ctx context.Context, _ string, gitDir string) ([]StashEntry, error) {
	oid := resolveRefInGitDir(gitDir, "refs/stash")
	if oid == "" {
		return nil, nil
	}
	out, code, err := gitexec.Run(ctx, filepath.Dir(gitDir), []string{"--git-dir=" + gitDir, "log", "-g", "--format=%H|%gd|%gs", "refs/stash"}, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
	})
	if err != nil || code != 0 {
		return nil, fmt.Errorf("privategit: collectStashEntries (code %d): %w: %s", code, err, strings.TrimSpace(string(out)))
	}
	var stashes []StashEntry
	for _, line := range bytes.Split(out, []byte{'\n'}) {
		s := strings.TrimSpace(string(line))
		if s == "" {
			continue
		}
		parts := strings.SplitN(s, "|", 3)
		if len(parts) >= 1 && len(parts[0]) == 40 && isHexString(parts[0]) {
			ref := fmt.Sprintf("stash@{%d}", len(stashes))
			if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
				ref = strings.TrimSpace(parts[1])
			}
			msg := "stash"
			if len(parts) == 3 && strings.TrimSpace(parts[2]) != "" {
				msg = strings.TrimSpace(parts[2])
			}
			stashes = append(stashes, StashEntry{
				Ref:     ref,
				OID:     strings.ToLower(parts[0]),
				Message: msg,
			})
		}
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
	if err := ensureViewRepoInitialized(ctx, m, view, "."); err != nil {
		return err
	}
	if err := syncViewGitOverlay(view); err != nil {
		return err
	}
	view.mu.Lock()
	repo := view.repos["."]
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
	for _, oid := range exportBoundary(ctx, view, repo.privateGitDir) {
		fmt.Fprintf(&revisions, "^%s\n", oid)
	}
	if err := os.MkdirAll(filepath.Join(dst, "pack"), 0o700); err != nil {
		return err
	}
	args := []string{"--git-dir=" + repo.privateGitDir, "pack-objects", "--revs", "--quiet", filepath.Join(dst, "pack", "pack")}
	output, code, err := gitexec.Run(ctx, repo.privateGitDir, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: []byte(revisions.String())})
	if err != nil || code != 0 {
		return errors.Join(err, fmt.Errorf("privategit: export checkpoint objects (exit %d): %s", code, strings.TrimSpace(string(output))))
	}
	return nil
}

// exportBoundary is what the destination already holds: its current ref tips that the private
// repository also has. History the destination has since deleted travels with the checkpoint.
// When the destination cannot be read, return no boundary so the full reachable history is
// exported instead of risking the omission of unlanded parent commits recorded in InitialRefs.
func exportBoundary(ctx context.Context, view *managedView, privateGitDir string) []string {
	out, code, err := gitexec.Run(ctx, view.trunkDir, []string{"for-each-ref", "--format=%(objectname)"}, gitexec.Opts{Profile: gitexec.ProfileHermetic})
	if err != nil || code != 0 {
		return nil
	}
	var query bytes.Buffer
	seen := map[string]bool{}
	for line := range strings.SplitSeq(string(out), "\n") {
		if oid := strings.TrimSpace(line); isHexString(oid) && !seen[oid] {
			seen[oid] = true
			query.WriteString(oid + "\n")
		}
	}
	if query.Len() == 0 {
		return nil
	}
	var present bytes.Buffer
	_, code, err = gitexec.RunTo(ctx, privateGitDir, []string{"--git-dir=" + privateGitDir, "cat-file", "--batch-check=%(objectname)"},
		gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: query.Bytes()}, &present)
	if err != nil || code != 0 {
		return nil
	}
	var boundary []string
	for line := range strings.SplitSeq(present.String(), "\n") {
		if fields := strings.Fields(line); len(fields) == 1 && isHexString(fields[0]) {
			boundary = append(boundary, fields[0])
		}
	}
	return boundary
}
