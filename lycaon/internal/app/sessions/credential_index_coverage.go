package sessions

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
)

// maxInvalidatedRepairs bounds consecutive full scans invalidated by ongoing
// watcher loss or unavailable coverage before surfacing a retryable error.
const (
	maxInvalidatedRepairs    = 2
	credentialStartupTimeout = 30 * time.Second
)

var (
	errCredentialCoverageLost        = projectroot.ErrCoverageLost
	errCredentialCoverageUnavailable = projectroot.ErrCoverageUnavailable
	errCredentialStartupTimeout      = errors.New("credential watcher startup timed out")
)

func isCoverageFailure(err error) bool {
	return errors.Is(err, errCredentialCoverageLost) || errors.Is(err, errCredentialCoverageUnavailable)
}

func coverageRestored(failed, current repochange.CredentialWatchCoverage) bool {
	if current.Faulted || current.Overflowed || !current.Watching || !current.Registered {
		return false
	}
	if current.Complete {
		if !failed.Complete || current.Incarnation != failed.Incarnation {
			return true
		}
		return false
	}
	if current.StableIncomplete && !failed.StableIncomplete && !failed.Complete {
		return true
	}
	return false
}

// sampleCoverage reads watcher health outside i.mu so filesystem health checks
// never block concurrent index state transitions.
func (i *credentialIndex) sampleCoverage(rootPath string) repochange.CredentialWatchCoverage {
	return i.coverage(rootPath)
}

// currentLocked reports whether root is settled and current against both the
// shared worktree stream and the credential-only boundary stream. Uses
// pre-resolved root.physicalKey so zero filesystem canonicalization runs under
// i.mu. Requires i.mu.
func (i *credentialIndex) currentLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage) bool {
	return root.ready && !root.full && root.err == nil && root.pending.empty() && root.credPending.empty() && !root.applying &&
		!root.coverageInvalid(cov, i.now()) &&
		repochange.EpochCurrentByKey(root.physicalKey, root.epoch) &&
		repochange.CredentialEpochCurrentByKey(root.physicalKey, root.credEpoch)
}

const maxStructuralProbePaths = 32

type pendingIrrelevantProof struct {
	root            *credentialRoot
	rootEpoch       repochange.Epoch
	rootCredEpoch   repochange.Epoch
	liveShared      repochange.Epoch
	liveCred        repochange.Epoch
	structuralPaths []string
}

// pendingProvenIrrelevantLocked checks whether root is settled locally and every
// undelivered generation in (root.epoch, liveShared] and (root.credEpoch, liveCred]
// is contiguously accounted for in the debouncers by changes proven unable to
// affect credential screening. Uses pre-resolved root.physicalKey so zero
// filesystem canonicalization runs under i.mu or d.mu. Requires i.mu.
func (i *credentialIndex) pendingProvenIrrelevantLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage) (pendingIrrelevantProof, bool) {
	if !root.ready || root.full || root.err != nil || !root.pending.empty() || !root.credPending.empty() || root.applying || root.coverageInvalid(cov, i.now()) {
		return pendingIrrelevantProof{}, false
	}
	if root.physicalKey == "" || !hasValidRootFSIdentity(root.fsIdentity()) {
		return pendingIrrelevantProof{}, false
	}
	liveShared, sharedChanges, sharedOK := repochange.PendingDebounceChangesByKey(root.physicalKey, root.epoch)
	if !sharedOK {
		return pendingIrrelevantProof{}, false
	}
	liveCred, credChanges, credOK := repochange.PendingCredentialDebounceChangesByKey(root.physicalKey, root.credEpoch)
	if !credOK {
		return pendingIrrelevantProof{}, false
	}
	var structural []string
	for _, list := range [][]repochange.WorktreeChange{sharedChanges, credChanges} {
		for _, ch := range list {
			norm := normalizeBatchRelPath(ch.Path)
			if norm == "" || norm == "." || isCredentialCandidatePath(norm) || root.hasKnownMatchLocked(norm) {
				return pendingIrrelevantProof{}, false
			}
			switch ch.Kind {
			case repochange.WorktreeChangeContent:
			case repochange.WorktreeChangeStructural:
				if len(structural) >= maxStructuralProbePaths {
					return pendingIrrelevantProof{}, false
				}
				structural = append(structural, norm)
			default:
				return pendingIrrelevantProof{}, false
			}
		}
	}
	return pendingIrrelevantProof{
		root:            root,
		rootEpoch:       root.epoch,
		rootCredEpoch:   root.credEpoch,
		liveShared:      liveShared,
		liveCred:        liveCred,
		structuralPaths: structural,
	}, true
}

// verifyStructuralIrrelevant opens an anchored os.Root verified against
// anchor's live pinned directory identity and walks each relative path
// component-by-component without following symlinks. Any missing pin,
// intermediate symlink, missing parent, replacement, non-regular leaf, or
// traversal error returns false conservatively.
func verifyStructuralIrrelevant(rootPath string, anchor *pinnedRootAnchor, relPaths []string) bool {
	if anchor == nil || !hasValidRootFSIdentity(anchor.identity()) {
		return false
	}
	expected := anchor.identity()
	if len(relPaths) == 0 {
		cur, err := os.Lstat(rootPath)
		return err == nil && hasValidRootFSIdentity(cur) && os.SameFile(expected, cur)
	}
	if len(relPaths) > maxStructuralProbePaths {
		return false
	}
	rootHandle, _, err := openVerifiedRoot(rootPath, expected)
	if err != nil {
		return false
	}
	defer func() { _ = rootHandle.Close() }()
	for _, rel := range relPaths {
		if !verifyAnchoredIrrelevantPath(rootHandle, rel) {
			return false
		}
	}
	endInfo, err := rootHandle.Stat(".")
	if err != nil || !endInfo.IsDir() || !os.SameFile(expected, endInfo) {
		return false
	}
	postInfo, err := os.Lstat(rootPath)
	return err == nil && hasValidRootFSIdentity(postInfo) && os.SameFile(expected, postInfo)
}

func verifyAnchoredIrrelevantPath(rootHandle *os.Root, rel string) bool {
	segments := strings.Split(rel, "/")
	cur := rootHandle
	var opened []*os.Root
	defer func() {
		for idx := len(opened) - 1; idx >= 0; idx-- {
			_ = opened[idx].Close()
		}
	}()
	for idx, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		info, err := cur.Lstat(seg)
		if idx == len(segments)-1 {
			if err != nil {
				return os.IsNotExist(err)
			}
			return info.Mode().IsRegular()
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		next, err := cur.OpenRoot(fspath.DirectoryRootPath(seg))
		if err != nil {
			return false
		}
		opened = append(opened, next)
		nextInfo, err := next.Stat(".")
		if err != nil || !nextInfo.IsDir() || !os.SameFile(info, nextInfo) {
			return false
		}
		cur = next
	}
	return false
}

// proofStillValidLocked confirms no state, coverage, or epoch changed while
// structural paths were probed outside i.mu. Uses pre-resolved physicalKey so
// zero filesystem canonicalization runs under i.mu. Requires i.mu.
func (i *credentialIndex) proofStillValidLocked(p pendingIrrelevantProof, cov repochange.CredentialWatchCoverage) bool {
	r := p.root
	return !r.withdrawn && r.ready && !r.full && r.err == nil && r.pending.empty() && r.credPending.empty() && !r.applying &&
		!r.coverageInvalid(cov, i.now()) &&
		r.epoch == p.rootEpoch && r.credEpoch == p.rootCredEpoch &&
		r.physicalKey != "" &&
		repochange.CurrentEpochByKey(r.physicalKey) == p.liveShared &&
		repochange.CurrentCredentialEpochByKey(r.physicalKey) == p.liveCred
}

// confirmAwaitStructuralProof acquires the root's live pinned anchor under
// i.mu, releases i.mu, runs the anchored structural probe, resamples coverage
// and root FS identity, releases the anchor strictly outside i.mu, and
// re-acquires i.mu. On return with withdrawn==false && current==false, i.mu
// remains held for the caller to proceed into waiting.
func (i *credentialIndex) confirmAwaitStructuralProof(root *credentialRoot, preCov repochange.CredentialWatchCoverage, proof pendingIrrelevantProof) (withdrawn, current bool, postCov repochange.CredentialWatchCoverage) {
	anchor := root.anchor
	if anchor == nil || !anchor.acquire() {
		return false, false, preCov
	}
	rootPath := root.path
	i.mu.Unlock()
	verified := verifyStructuralIrrelevant(rootPath, anchor, proof.structuralPaths)
	if i.onAfterStructuralProbe != nil {
		i.onAfterStructuralProbe(root.id)
	}
	postCov = i.sampleCoverage(rootPath)
	var postInfo fs.FileInfo
	var statErr error
	if verified {
		postInfo, statErr = os.Lstat(rootPath)
	}
	// Release the reader pin strictly outside i.mu so any final close never
	// runs while holding i.mu (including when this function returns locked).
	anchor.release()
	i.mu.Lock()
	if root.withdrawn {
		i.mu.Unlock()
		return true, false, postCov
	}
	if verified && statErr == nil && root.anchor == anchor && sameRootFSIdentity(root.fsIdentity(), postInfo) &&
		sameSampledCoverage(preCov, postCov) && i.proofStillValidLocked(proof, postCov) {
		i.mu.Unlock()
		return false, true, postCov
	}
	if statErr == nil && root.anchor == anchor && sameRootFSIdentity(root.fsIdentity(), postInfo) &&
		sameSampledCoverage(preCov, postCov) && i.currentLocked(root, postCov) {
		i.mu.Unlock()
		return false, true, postCov
	}
	return false, false, postCov
}

// coverageInvalid reports whether root's watcher coverage requires a full
// repair pass. Only Complete coverage or explicit StableIncomplete capacity
// exhaustion may reuse a prior validation. Starting, unwatched, or faulted
// bindings, registration failures, overflows, incarnation changes, and newly
// detected shortfalls invalidate immediately and never inherit the 15-minute
// exception.
func (r *credentialRoot) coverageInvalid(cov repochange.CredentialWatchCoverage, now time.Time) bool {
	if cov.Faulted || cov.Overflowed || cov.Starting {
		return true
	}
	if cov.Complete {
		return r.covState.incarnation != 0 && cov.Incarnation != 0 && (cov.Incarnation != r.covState.incarnation || cov.LossEpoch != r.covState.lossEpoch)
	}
	if !cov.StableIncomplete {
		return true
	}
	if r.covState.incarnation != 0 && cov.Incarnation != r.covState.incarnation {
		return true
	}
	if cov.LossEpoch != r.covState.lossEpoch {
		return true
	}
	if r.covState.validatedComplete {
		return true
	}
	return now.Sub(r.validated) >= repochange.CoverageRevalidationInterval
}

// scanLossOccurred reports whether watcher coverage suffered a fault,
// overflow, rebind, or loss between the start and end of a full scan.
func scanLossOccurred(step credentialStep, endCov repochange.CredentialWatchCoverage) bool {
	if endCov.Faulted || endCov.Overflowed {
		return true
	}
	if endCov.LossEpoch != step.lossEpoch {
		return true
	}
	if step.incarnation != 0 && endCov.Incarnation != step.incarnation {
		return true
	}
	if step.validatedComplete && !endCov.Complete {
		return true
	}
	return false
}

func hasResyncChange(event repochange.Event) bool {
	for _, ch := range event.Changes {
		if ch.Kind == repochange.WorktreeChangeResync {
			return true
		}
	}
	return false
}

// canSuppressOpeningLocked reports whether event is a proven pure opening
// resync already covered by root's last complete full scan on the same
// continuously covered watcher identity and exact bound root path.
func canSuppressOpeningLocked(root *credentialRoot, event repochange.Event, cov repochange.CredentialWatchCoverage) (repochange.OpeningProvenance, bool) {
	opening, ok := event.PureOpening()
	if !ok {
		return repochange.OpeningProvenance{}, false
	}
	if !root.ready || !root.covState.validatedComplete || !cov.Complete {
		return repochange.OpeningProvenance{}, false
	}
	if root.covState.incarnation == 0 || cov.Incarnation != root.covState.incarnation || opening.Incarnation != root.covState.incarnation {
		return repochange.OpeningProvenance{}, false
	}
	if cov.LossEpoch != root.covState.lossEpoch {
		return repochange.OpeningProvenance{}, false
	}
	if filepath.Clean(event.ProjectDir) != filepath.Clean(root.path) {
		return repochange.OpeningProvenance{}, false
	}
	if root.validatedEpoch.BootID == "" || root.validatedEpoch.BootID != opening.Epoch.BootID {
		return repochange.OpeningProvenance{}, false
	}
	if root.validatedEpoch.Value < opening.Epoch.Value {
		return repochange.OpeningProvenance{}, false
	}
	return opening, true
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

type scanTargetOutcome uint8

const (
	scanTargetTraverse scanTargetOutcome = iota
	scanTargetRetireOnly
)
