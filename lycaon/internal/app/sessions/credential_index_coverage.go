package sessions

import (
	"errors"
	"path/filepath"
	"time"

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

type credentialAwaitTarget struct {
	epoch     repochange.Epoch
	credEpoch repochange.Epoch
}

func snapshotAwaitTarget(rootPath string) credentialAwaitTarget {
	return credentialAwaitTarget{
		epoch:     repochange.CurrentEpoch(rootPath),
		credEpoch: repochange.CurrentCredentialEpoch(rootPath),
	}
}

func epochAtLeast(applied, target repochange.Epoch) bool {
	return target.BootID != "" && applied.BootID == target.BootID && applied.Value >= target.Value
}

// currentLocked reports whether root is settled and current against both the
// shared worktree stream and the credential-only boundary stream. Requires i.mu.
func (i *credentialIndex) currentLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage) bool {
	return root.ready && !root.full && root.err == nil && root.pending.empty() && root.credPending.empty() && !root.applying &&
		!root.coverageInvalid(cov, i.now()) &&
		repochange.EpochCurrent(root.path, root.epoch) &&
		repochange.CredentialEpochCurrent(root.path, root.credEpoch)
}

// reachedTargetLocked reports whether root has reconciled at least the
// admission watermark target with valid coverage and no pending full repair.
// Requires i.mu.
func (i *credentialIndex) reachedTargetLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage, target credentialAwaitTarget) bool {
	return root.ready && !root.full && root.err == nil && !root.coverageInvalid(cov, i.now()) &&
		epochAtLeast(root.epoch, target.epoch) &&
		epochAtLeast(root.credEpoch, target.credEpoch)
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
