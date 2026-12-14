package sessions

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
)

// maxInvalidatedRepairs bounds consecutive full scans invalidated by ongoing
// watcher loss or unavailable coverage before surfacing a retryable error.
const (
	maxInvalidatedRepairs    = 2
	credentialStartupTimeout = 30 * time.Second
)

var (
	errCredentialCoverageLost        = errors.New("credential watcher coverage lost during scan")
	errCredentialCoverageUnavailable = errors.New("credential watcher coverage unavailable")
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
// shared worktree stream and the credential-only boundary stream. Requires i.mu.
func (i *credentialIndex) currentLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage) bool {
	return root.ready && root.err == nil && len(root.queue) == 0 && len(root.credQueue) == 0 && !root.applying &&
		!root.coverageInvalid(cov, i.now()) &&
		repochange.EpochCurrent(root.path, root.epoch) &&
		repochange.CredentialEpochCurrent(root.path, root.credEpoch)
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
		return r.incarnation != 0 && cov.Incarnation != 0 && (cov.Incarnation != r.incarnation || cov.LossEpoch != r.lossEpoch)
	}
	if !cov.StableIncomplete {
		return true
	}
	if r.incarnation != 0 && cov.Incarnation != r.incarnation {
		return true
	}
	if cov.LossEpoch != r.lossEpoch {
		return true
	}
	if r.validatedComplete {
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
	if !root.ready || !root.validatedComplete || !cov.Complete {
		return repochange.OpeningProvenance{}, false
	}
	if root.incarnation == 0 || cov.Incarnation != root.incarnation || opening.Incarnation != root.incarnation {
		return repochange.OpeningProvenance{}, false
	}
	if cov.LossEpoch != root.lossEpoch {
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
	scanTargetError
)

// inspectCredentialScanTarget validates every component along rel through an
// open root-anchored handle without following symlinks. It separates:
//   - scanTargetTraverse: safe to walk under rootHandle
//   - scanTargetRetireOnly: missing, symlink, .git dir, or private ancestor
//     (must retire known descendants without enumerating outside/private paths)
//   - scanTargetError: permission or OS access failure (must fail closed)
func inspectCredentialScanTarget(rootHandle *os.Root, rootPath, rel string) (scanTargetOutcome, error) {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." {
		return scanTargetTraverse, nil
	}
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") {
		return scanTargetError, errors.New("credential index path leaves root")
	}
	segments := strings.Split(rel, "/")
	for idx := range segments {
		prefix := strings.Join(segments[:idx+1], "/")
		info, lstatErr := rootHandle.Lstat(filepath.FromSlash(prefix))
		if lstatErr != nil {
			if errors.Is(lstatErr, fs.ErrNotExist) {
				return scanTargetRetireOnly, nil
			}
			return scanTargetError, lstatErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return scanTargetRetireOnly, nil
		}
		if segments[idx] == ".git" && info.IsDir() {
			return scanTargetRetireOnly, nil
		}
		if repochange.IsPrivatePath(filepath.Join(rootPath, filepath.FromSlash(prefix))) {
			return scanTargetRetireOnly, nil
		}
	}
	return scanTargetTraverse, nil
}
