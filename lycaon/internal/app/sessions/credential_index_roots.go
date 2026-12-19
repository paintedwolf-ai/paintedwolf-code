package sessions

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/repochange"
)

// newCredentialRoot admits one root generation. refusal is why its anchor
// could not be opened, if it could not.
func newCredentialRoot(row db.ProjectRoots, anchor *pinnedRootAnchor, physicalKey string, refusal error) *credentialRoot {
	r := &credentialRoot{
		projectID:      row.ProjectID,
		id:             row.ID,
		path:           row.Path,
		label:          row.Label,
		physicalKey:    physicalKey,
		anchor:         anchor,
		known:          map[string]bool{},
		committedKnown: map[string]struct{}{},
		settled:        make(chan struct{}),
		trace:          credentialRootTrace{lifetimeID: nextCredentialRootLifetime.Add(1)},
	}
	switch {
	case anchor != nil && hasValidRootFSIdentity(anchor.identity()):
	case errors.Is(refusal, descriptors.ErrCapacity):
		r.err = fmt.Errorf("%w: %w", errCredentialCoverageUnavailable, refusal)
		r.failure.kind = credentialFailureCapacity
	default:
		r.err = errCredentialRootIdentityChanged
		r.failure.kind = credentialFailureTransient
		r.failure.transientExhausted = true
	}
	return r
}

func (r *credentialRoot) fsIdentity() fs.FileInfo {
	if r == nil {
		return nil
	}
	return r.anchor.identity()
}

func credentialRootKey(projectID, rootID string) string { return projectID + "\x00" + rootID }

func (r *credentialRoot) key() string { return credentialRootKey(r.projectID, r.id) }

func (r *credentialRoot) applyKnownCommittedLocked(muts []knownMutation) {
	if r.committedKnown == nil {
		r.committedKnown = map[string]struct{}{}
	}
	for _, mut := range muts {
		if mut.exists {
			r.committedKnown[mut.path] = struct{}{}
		} else {
			delete(r.committedKnown, mut.path)
		}
	}
}

func (r *credentialRoot) hasKnownMatchLocked(norm string) bool {
	if len(r.committedKnown) == 0 {
		return false
	}
	if _, ok := r.committedKnown[norm]; ok {
		return true
	}
	target := strings.ToLower(norm)
	prefix := target + "/"
	for known := range r.committedKnown {
		alias := strings.ToLower(known)
		if alias == target || strings.HasPrefix(alias, prefix) {
			return true
		}
	}
	return false
}

func hasValidRootFSIdentity(info fs.FileInfo) bool {
	return info != nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func sameRootFSIdentity(recorded, current fs.FileInfo) bool {
	if recorded == nil || current == nil {
		return false
	}
	return os.SameFile(recorded, current)
}

func sameSampledCoverage(a, b repochange.CredentialWatchCoverage) bool {
	return a.Watching == b.Watching &&
		a.Registered == b.Registered &&
		a.Complete == b.Complete &&
		a.StableIncomplete == b.StableIncomplete &&
		a.Faulted == b.Faulted &&
		a.Overflowed == b.Overflowed &&
		a.Starting == b.Starting &&
		a.Incarnation == b.Incarnation &&
		a.LossEpoch == b.LossEpoch
}

func sameCredentialRootDir(left, right string) bool {
	if filepath.Clean(left) == filepath.Clean(right) {
		return true
	}
	leftCanonical := gitrepo.CanonicalDir(left)
	return leftCanonical != "" && leftCanonical == gitrepo.CanonicalDir(right)
}

func (i *credentialIndex) projectCurrent(ctx context.Context, projectID string) (bool, error) {
	rows, err := i.files.queries.ListProjectRoots(ctx, projectID)
	if err != nil {
		return false, err
	}
	admitted := make(map[string]db.ProjectRoots, len(rows))
	for _, row := range rows {
		if !confine.PathObservationRestricted(row.Path) {
			admitted[credentialRootKey(row.ProjectID, row.ID)] = row
		}
	}
	i.mu.Lock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
		i.mu.Unlock()
		return true, nil
	}
	checkRoots := make([]*credentialRoot, 0, len(admitted))
	anchors := make(map[*credentialRoot]*pinnedRootAnchor, len(admitted))
	acquired := make([]*pinnedRootAnchor, 0, len(admitted))
	for key, row := range admitted {
		root := i.roots[key]
		if root == nil || root.path != row.Path || root.withdrawn || root.anchor == nil || !root.anchor.acquire() {
			i.mu.Unlock()
			releasePinnedAnchors(acquired)
			return false, nil
		}
		anchors[root] = root.anchor
		acquired = append(acquired, root.anchor)
		checkRoots = append(checkRoots, root)
	}
	for key, root := range i.roots {
		if root.projectID == projectID && !root.withdrawn {
			if _, ok := admitted[key]; !ok {
				i.mu.Unlock()
				releasePinnedAnchors(acquired)
				return false, nil
			}
		}
	}
	i.mu.Unlock()

	sampled := make(map[string]*credentialRoot, len(checkRoots))
	covs := make(map[*credentialRoot]repochange.CredentialWatchCoverage, len(checkRoots))
	infos := make(map[*credentialRoot]fs.FileInfo, len(checkRoots))
	for _, root := range checkRoots {
		sampled[root.key()] = root
		covs[root] = i.sampleCoverage(root.path)
		if info, statErr := os.Lstat(root.path); statErr == nil && hasValidRootFSIdentity(info) {
			infos[root] = info
		}
	}
	// Re-sample coverage on multi-root projects so a watcher health change on an
	// earlier root during multi-root sampling cannot be hidden by its earlier sample.
	if len(checkRoots) > 1 {
		for _, root := range checkRoots {
			if !sameSampledCoverage(covs[root], i.sampleCoverage(root.path)) {
				releasePinnedAnchors(acquired)
				return false, nil
			}
		}
	}

	i.mu.Lock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
		i.mu.Unlock()
		releasePinnedAnchors(acquired)
		return true, nil
	}
	if !i.sameProjectRootsLocked(projectID, checkRoots, sampled, infos, anchors) {
		i.mu.Unlock()
		releasePinnedAnchors(acquired)
		return false, nil
	}
	var structuralProofs []pendingIrrelevantProof
	for _, root := range checkRoots {
		if i.currentLocked(root, covs[root]) {
			continue
		}
		proof, ok := i.pendingProvenIrrelevantLocked(root, covs[root])
		if !ok {
			i.mu.Unlock()
			releasePinnedAnchors(acquired)
			return false, nil
		}
		if len(proof.structuralPaths) > 0 {
			structuralProofs = append(structuralProofs, proof)
		}
	}
	i.mu.Unlock()
	if len(structuralProofs) == 0 {
		releasePinnedAnchors(acquired)
		return true, nil
	}
	for _, proof := range structuralProofs {
		if !i.walkFS.probe(proof.root.path, anchors[proof.root], proof.structuralPaths) {
			releasePinnedAnchors(acquired)
			return false, nil
		}
	}
	// Resample coverage and root FS identity for every root after unlocked probing
	// so intervening watcher loss or root replacement cannot be hidden.
	postCovs := make(map[*credentialRoot]repochange.CredentialWatchCoverage, len(checkRoots))
	postInfos := make(map[*credentialRoot]fs.FileInfo, len(checkRoots))
	for _, root := range checkRoots {
		postCov := i.sampleCoverage(root.path)
		if !sameSampledCoverage(covs[root], postCov) {
			releasePinnedAnchors(acquired)
			return false, nil
		}
		postCovs[root] = postCov
		postInfo, statErr := os.Lstat(root.path)
		if statErr != nil || !hasValidRootFSIdentity(postInfo) || !sameRootFSIdentity(infos[root], postInfo) {
			releasePinnedAnchors(acquired)
			return false, nil
		}
		postInfos[root] = postInfo
	}
	// Release all reader pins strictly outside i.mu before the final check.
	releasePinnedAnchors(acquired)
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
		return true, nil
	}
	if !i.sameProjectRootsLocked(projectID, checkRoots, sampled, postInfos, anchors) {
		return false, nil
	}
	for _, proof := range structuralProofs {
		if !i.proofStillValidLocked(proof, postCovs[proof.root]) {
			return false, nil
		}
	}
	for _, root := range checkRoots {
		if i.currentLocked(root, postCovs[root]) {
			continue
		}
		proof, ok := i.pendingProvenIrrelevantLocked(root, postCovs[root])
		if !ok {
			return false, nil
		}
		if len(proof.structuralPaths) > 0 && !containsValidProof(structuralProofs, proof) {
			return false, nil
		}
	}
	return true, nil
}

func (i *credentialIndex) sameProjectRootsLocked(
	projectID string,
	checkRoots []*credentialRoot,
	sampled map[string]*credentialRoot,
	infos map[*credentialRoot]fs.FileInfo,
	anchors map[*credentialRoot]*pinnedRootAnchor,
) bool {
	liveCount := 0
	for key, root := range i.roots {
		if root.projectID != projectID || root.withdrawn {
			continue
		}
		liveCount++
		if sampled[key] != root {
			return false
		}
	}
	if liveCount != len(checkRoots) {
		return false
	}
	for _, root := range checkRoots {
		if i.roots[root.key()] != root || root.withdrawn || root.anchor == nil || root.anchor != anchors[root] ||
			!sameRootFSIdentity(root.fsIdentity(), infos[root]) {
			return false
		}
	}
	return true
}

func containsValidProof(verified []pendingIrrelevantProof, candidate pendingIrrelevantProof) bool {
	for _, p := range verified {
		if p.root == candidate.root && p.rootEpoch == candidate.rootEpoch && p.rootCredEpoch == candidate.rootCredEpoch &&
			p.liveShared == candidate.liveShared && p.liveCred == candidate.liveCred {
			return true
		}
	}
	return false
}

// admit reconciles the project's attached roots and schedules each stale one.
func (i *credentialIndex) admit(ctx context.Context, projectID string) ([]*credentialRoot, error) {
	rows, err := i.files.queries.ListProjectRoots(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var admitted []db.ProjectRoots
	regs := make(map[string]func(), len(rows))
	for _, row := range rows {
		if !confine.PathObservationRestricted(row.Path) {
			admitted = append(admitted, row)
			// Register credential consumer before any baseline cut reads epochs.
			register := i.register
			if register == nil {
				register = repochange.RegisterCredentialRoot
			}
			regs[credentialRootKey(row.ProjectID, row.ID)] = register(ctx, row.Path)
		}
	}
	i.revalidateBlocked(admitted)
	roots := i.reconcileRootsWithRegistrations(ctx, projectID, admitted, regs)
	return roots, nil
}

func (i *credentialIndex) prepareReconcileCandidates(
	admitted []db.ProjectRoots,
	infos map[string]fs.FileInfo,
) (observed map[string]*credentialRoot, candidates map[string]*pinnedRootAnchor, refusals map[string]error, closed bool) {
	observed = make(map[string]*credentialRoot, len(admitted))
	var needAnchor []db.ProjectRoots
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		return nil, nil, nil, true
	}
	for _, row := range admitted {
		key := credentialRootKey(row.ProjectID, row.ID)
		root := i.roots[key]
		observed[key] = root
		if root == nil || root.path != row.Path || root.anchor == nil ||
			(infos[key] != nil && !os.SameFile(root.fsIdentity(), infos[key])) {
			needAnchor = append(needAnchor, row)
		}
	}
	i.mu.Unlock()
	candidates = make(map[string]*pinnedRootAnchor, len(needAnchor))
	refusals = make(map[string]error)
	for _, row := range needAnchor {
		key := credentialRootKey(row.ProjectID, row.ID)
		if anchor, err := i.walkFS.openAnchor(i.capacity, row.Path); anchor != nil {
			candidates[key] = anchor
		} else {
			refusals[key] = err
		}
	}
	return observed, candidates, refusals, false
}

func (i *credentialIndex) reconcileRootsWithRegistrations(ctx context.Context, projectID string, admitted []db.ProjectRoots, regs map[string]func()) []*credentialRoot {
	covs := make(map[string]repochange.CredentialWatchCoverage, len(admitted))
	infos := make(map[string]fs.FileInfo, len(admitted))
	physKeys := make(map[string]string, len(admitted))
	for _, row := range admitted {
		key := credentialRootKey(row.ProjectID, row.ID)
		covs[key] = i.sampleCoverage(row.Path)
		physKeys[key] = repochange.PhysicalKey(row.Path)
		if info, err := os.Lstat(row.Path); err == nil && hasValidRootFSIdentity(info) {
			infos[key] = info
		}
	}
	observed, candidates, refusals, closed := i.prepareReconcileCandidates(admitted, infos)
	if closed {
		for _, unreg := range regs {
			if unreg != nil {
				unreg()
			}
		}
		return nil
	}
	var releaseUnregs []func()
	var releaseAnchors []*pinnedRootAnchor
	i.mu.Lock()
	if _, forgotten := i.forgotten[projectID]; i.closed || forgotten {
		i.mu.Unlock()
		for _, anchor := range candidates {
			releaseAnchors = append(releaseAnchors, anchor)
		}
		releaseOwnerAnchors(releaseAnchors)
		for _, unreg := range regs {
			if unreg != nil {
				unreg()
			}
		}
		return nil
	}
	attached := make(map[string]bool, len(admitted))
	roots := make([]*credentialRoot, 0, len(admitted))
	for _, row := range admitted {
		key := credentialRootKey(row.ProjectID, row.ID)
		attached[key] = true
		root := i.roots[key]
		// If a concurrent admission already installed a newer generation while
		// we were unlocked, preserve the newer generation and discard our
		// stale candidate rather than clobbering it with outdated infos.
		if root != observed[key] && root != nil && root.path == row.Path && !root.withdrawn {
			if regs != nil && regs[key] != nil {
				if root.unregisterWatch == nil {
					root.unregisterWatch = regs[key]
				} else {
					releaseUnregs = append(releaseUnregs, regs[key])
				}
				delete(regs, key)
			}
			root.label = row.Label
			roots = append(roots, root)
			continue
		}
		needsReplace := root == nil || root.path != row.Path
		if !needsReplace {
			currentInfo := infos[key]
			recorded := root.fsIdentity()
			switch {
			case recorded != nil && currentInfo != nil && !os.SameFile(recorded, currentInfo):
				needsReplace = true
			case recorded == nil && currentInfo != nil:
				needsReplace = true
			case recorded != nil && currentInfo == nil:
				// A vanished folder retires its anchor; the folder's return re-anchors.
				needsReplace = true
			}
		}
		if needsReplace {
			candidate := candidates[key]
			delete(candidates, key)
			replacement := newCredentialRoot(row, candidate, physKeys[key], refusals[key])
			if replacement.failure.kind == credentialFailureCapacity {
				i.retryWhenCapacityFreesLocked(ctx, projectID)
			}
			if regs != nil {
				replacement.unregisterWatch = regs[key]
				delete(regs, key)
			}
			if root != nil {
				if root.unregisterWatch != nil {
					releaseUnregs = append(releaseUnregs, root.unregisterWatch)
					root.unregisterWatch = nil
				}
				if a := i.detach(root); a != nil {
					releaseAnchors = append(releaseAnchors, a)
				}
				// Both generations use the same access lock for this key.
				replacement.known = root.known
				for k := range root.committedKnown {
					replacement.committedKnown[k] = struct{}{}
				}
			}
			root = replacement
			i.roots[key] = root
		} else if regs != nil && regs[key] != nil {
			if root.unregisterWatch == nil {
				root.unregisterWatch = regs[key]
			} else {
				releaseUnregs = append(releaseUnregs, regs[key])
			}
			delete(regs, key)
		}
		root.label = row.Label
		roots = append(roots, root)
	}
	for _, anchor := range candidates {
		releaseAnchors = append(releaseAnchors, anchor)
	}
	for key, root := range i.roots {
		if root.projectID == projectID && !attached[key] {
			if a := i.withdraw(ctx, root); a != nil {
				releaseAnchors = append(releaseAnchors, a)
			}
		}
	}
	for _, root := range roots {
		cov := covs[root.key()]
		if _, irrelevant := i.pendingProvenIrrelevantLocked(root, cov); irrelevant {
			continue
		}
		i.kickLocked(ctx, root, cov)
	}
	i.mu.Unlock()
	releaseOwnerAnchors(releaseAnchors)
	for _, unreg := range releaseUnregs {
		unreg()
	}
	for _, unreg := range regs {
		if unreg != nil {
			unreg()
		}
	}
	return roots
}

// withdraw stops a root's work and retires its bindings in the background. It
// requires i.mu and returns any retired root anchor to release outside i.mu.
func (i *credentialIndex) withdraw(ctx context.Context, root *credentialRoot) *pinnedRootAnchor {
	anchor := i.detach(root)
	ctx, finish, err := i.work.Begin(context.WithoutCancel(ctx))
	if err != nil {
		return anchor
	}
	go func() {
		defer finish()
		defer i.unregisterRoot(root)
		if err := i.retire(ctx, root); err != nil && !errors.Is(err, context.Canceled) {
			slog.WarnContext(ctx, "credential-file evidence retirement failed", "project_id", root.projectID, "root_id", root.id)
		}
	}()
	return anchor
}

// detach removes a root from the index and cancels its runner. It requires
// i.mu and returns the root's pinned anchor so callers release it outside i.mu.
func (i *credentialIndex) detach(root *credentialRoot) *pinnedRootAnchor {
	root.withdrawn = true
	if root.cancel != nil {
		root.cancel()
	}
	if i.roots[root.key()] == root {
		delete(i.roots, root.key())
	}
	i.signal(root)
	return root.anchor
}

func (i *credentialIndex) unregisterRoot(root *credentialRoot) {
	if root == nil {
		return
	}
	i.mu.Lock()
	unreg := root.unregisterWatch
	root.unregisterWatch = nil
	i.mu.Unlock()
	if unreg != nil {
		unreg()
	}
}
