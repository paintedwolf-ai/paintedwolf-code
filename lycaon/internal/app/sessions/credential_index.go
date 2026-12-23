package sessions

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/keylock"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workscope"
	"github.com/lycaon/lycaon/pkg/api"
)

var nextCredentialRootLifetime atomic.Uint64

type credentialRootTrace struct {
	lifetimeID   uint64
	jobSeq       uint64
	stepSeq      uint64
	owner        credentialJobOwner
	jobWorkUnits atomic.Uint64
}

type credentialRootFailure struct {
	kind               credentialFailureKind
	transientRepairs   int
	transientExhausted bool
	pendingBackoff     time.Duration
}

type credentialRootWorkCounts struct {
	totalDirectories    atomic.Int64
	totalCandidateOpens atomic.Int64
}

// credentialRoot is one admitted root. known belongs to the holder of the
// root's access lock; the remaining state is guarded by credentialIndex.mu.
type credentialRoot struct {
	projectID, id, path, label string
	anchor                     *pinnedRootAnchor
	known                      map[string]bool

	// ready means that a full read finished. evidence is what the root's reads
	// saw, and alone decides whether they are still current.
	ready    bool
	evidence repochange.Evidence
	// unconfirmed lists the paths a waiter found changed on disk and that no
	// step has read again yet.
	unconfirmed map[string]struct{}
	// full asks for another full read, for fullReason. fullBegan orders the
	// last one among requests.
	full       bool
	fullReason credentialStepReason
	fullBegan  uint64
	err        error
	failure    credentialRootFailure

	running bool
	// applying marks a step taken off the queue but not yet settled.
	applying         bool
	cancel           context.CancelFunc
	withdrawn        bool
	passes           int
	counts           credentialRootWorkCounts
	settled          chan struct{}
	trace            credentialRootTrace
	activeStepReason api.CredentialIndexingStepReason

	// Counts of the running step, read by waiters without the root's lock.
	directories, credentialFiles atomic.Int64
	activeStats                  atomic.Pointer[credentialStepStats]

	waiters credentialWaiterSet
}

type credentialWaiterSet struct {
	mu      sync.Mutex
	nextID  uint64
	entries map[uint64]credentialProgressWaiter
}

// credentialStep reads a whole root, or the paths a waiter found changed.
type credentialStep struct {
	full        bool
	paths       []string
	reason      credentialStepReason
	jobSeq      uint64
	stepNumber  uint64
	ownerCallID string
	ownerRole   string
}

type credentialIndex struct {
	files    *credentialFiles
	access   keylock.Group
	work     workscope.Group
	events   activityPublisher
	walkFS   credentialWalkFS
	capacity anchorCapacity
	// steps receives the diagnostic record of every settled step.
	steps  func(context.Context, credentialStepRecord)
	now    func() time.Time
	after  func(time.Duration) <-chan time.Time
	onScan func(rootPath, path string)
	// watch opens the shared watcher on an admitted root, for the source
	// catalog. Screening does not depend on it.
	watch func(ctx context.Context, rootPath string)

	mu        sync.Mutex
	roots     map[string]*credentialRoot
	forgotten map[string]struct{}
	closed    bool
	// order numbers requests and full passes, so that a request can tell
	// whether a pass began after it.
	order uint64

	// capacityRefused holds projects with a root refused for descriptor
	// capacity; one waiter re-admits them once a watch slot is granted.
	capacityRefused map[string]struct{}
	capacityWaiting bool
}

func newCredentialIndex(files *credentialFiles, events activityPublisher) *credentialIndex {
	return &credentialIndex{
		files:     files,
		events:    events,
		walkFS:    osCredentialWalkFS(),
		capacity:  descriptors.Process(),
		steps:     logCredentialStep,
		now:       time.Now,
		after:     time.After,
		watch:     repochange.EnsureRoot,
		roots:     map[string]*credentialRoot{},
		forgotten: map[string]struct{}{},

		capacityRefused: map[string]struct{}{},
	}
}

func (c *credentialFiles) indexing() bool {
	return c != nil && c.index != nil && c.harvest != nil && c.fp != nil
}

func (c *credentialFiles) closeCredentialIndex(ctx context.Context) error {
	if c == nil || c.index == nil {
		return nil
	}
	c.index.work.Stop()
	c.index.mu.Lock()
	c.index.closed = true
	c.index.mu.Unlock()
	err := c.index.work.Wait(ctx)
	c.index.mu.Lock()
	var anchors []*pinnedRootAnchor
	for key, root := range c.index.roots {
		if a := c.index.detach(root); a != nil {
			anchors = append(anchors, a)
		}
		delete(c.index.roots, key)
	}
	c.index.mu.Unlock()
	releaseOwnerAnchors(anchors)
	return err
}

// RetryCoverage clears the project's exhausted failures, so that a deliberate
// retry by the user attempts a fresh full read.
func (c *credentialFiles) RetryCoverage(projectID string) {
	if !c.indexing() || projectID == "" {
		return
	}
	c.index.RetryCoverage(projectID)
}

// Start begins indexing the project's roots without waiting for them.
func (c *credentialFiles) Start(projectID string) {
	if !c.indexing() || projectID == "" {
		return
	}
	i := c.index
	ctx, finish, err := i.work.Begin(context.Background())
	if err != nil {
		return
	}
	go func() {
		defer finish()
		startCtx := observability.WithCallIdentity(ctx, observability.CallIdentity{
			Role:    observability.CallRoleBackground,
			Purpose: "credential_start",
		})
		if _, err := i.admit(startCtx, projectID); err != nil && !errors.Is(err, context.Canceled) {
			slog.WarnContext(startCtx, "credential-file index unavailable", "project_id", projectID)
		}
	}()
}

// Current reports whether every admitted root of the project is current on disk,
// without waiting for any read.
func (c *credentialFiles) Current(ctx context.Context, projectID string) (bool, error) {
	if !c.indexing() || projectID == "" {
		return true, nil
	}
	ctx, finish, err := c.index.work.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer finish()
	current, err := c.index.projectCurrent(ctx, projectID)
	if err != nil || !current {
		return false, err
	}
	changed, err := c.index.confirmProject(ctx, projectID, c.index.nextOrder(), false)
	return err == nil && !changed, err
}

// Await returns once every admitted root of the project is current on disk, as
// of the call. A waiter that stops early leaves the builds running. A
// session's wait on a root is shown once it has lasted credentialWaitShown.
func (c *credentialFiles) Await(ctx context.Context, wait tools.CredentialWait) error {
	if !c.indexing() || wait.ProjectID == "" {
		return nil
	}
	ctx, finish, err := c.index.work.Begin(ctx)
	if err != nil {
		return err
	}
	defer finish()
	ctx = observability.WithCallIdentity(ctx, callIdentityForWait(ctx, wait))
	shownAt := c.index.now().Add(credentialWaitShown)
	asked, confirmed := c.index.nextOrder(), false
	for {
		roots, err := c.index.admit(ctx, wait.ProjectID)
		if err != nil {
			return err
		}
		replaced := false
		for _, root := range roots {
			withdrawn, err := c.index.await(ctx, root, newCredentialWaitActivity(c.index, wait, root), shownAt, wait.ObserveRootWait)
			if err != nil {
				return err
			}
			replaced = replaced || withdrawn
		}
		if replaced {
			continue
		}
		if !confirmed {
			// One comparison per call is enough: whatever it finds is read after
			// the call began.
			changed, err := c.index.confirmProject(ctx, wait.ProjectID, asked, true)
			if err != nil {
				return err
			}
			confirmed = true
			if changed {
				continue
			}
		}
		// Roots may have been attached, replaced or removed while waiting.
		current, err := c.index.projectCurrent(ctx, wait.ProjectID)
		if err != nil {
			return err
		}
		if current {
			return nil
		}
	}
}

// await blocks until root has nothing left to read. It reports a withdrawn root
// so the caller can admit its replacement.
func (i *credentialIndex) await(ctx context.Context, root *credentialRoot, activity *credentialWaitActivity,
	shownAt time.Time, observe func(tools.CredentialRootWait)) (withdrawn bool, err error) {
	var started time.Time
	var waitSpan *observability.PhaseSpan
	var joinedJobSeq uint64
	var unregisterWaiter func()
	defer func() {
		if unregisterWaiter != nil {
			unregisterWaiter()
		}
		endWaitSpan(waitSpan, withdrawn, err)
	}()
	if observe != nil {
		defer func() {
			if !started.IsZero() {
				observe(tools.CredentialRootWait{RootID: root.id, Duration: i.now().Sub(started), Failed: err != nil, Withdrawn: withdrawn})
			}
		}()
	}
	var tick <-chan time.Time
	if activity != nil {
		tick = i.after(max(0, shownAt.Sub(i.now())))
		defer activity.finish(ctx)
	}
	kicked := false
	probed := false
	for {
		i.mu.Lock()
		if root.withdrawn {
			i.mu.Unlock()
			return true, nil
		}
		if root.settledLocked() {
			i.mu.Unlock()
			return false, nil
		}
		if !root.running {
			if !probed && (root.failure.kind == credentialFailureDenied || root.failure.kind == credentialFailureOversized) {
				probed = true
				i.mu.Unlock()
				if i.revalidateRootBlocked(root) {
					continue
				}
				i.mu.Lock()
				if root.withdrawn {
					i.mu.Unlock()
					return true, nil
				}
			}
			if issue := root.settledFailureLocked(kicked); issue != nil {
				i.mu.Unlock()
				return false, issue
			}
			kicked = true
			i.kickLocked(ctx, root)
			i.mu.Unlock()
			continue
		}
		settled := root.settled
		owner := root.trace.owner
		stepSeq := root.trace.stepSeq
		i.mu.Unlock()
		if waitSpan == nil || joinedJobSeq != owner.jobSeq {
			if unregisterWaiter != nil {
				unregisterWaiter()
				unregisterWaiter = nil
			}
			if waitSpan != nil {
				endWaitSpan(waitSpan, false, nil)
				waitSpan = nil
			}
			joinedJobID := root.joinedJobID(owner.jobSeq)
			waitSpan = i.newWaitSpan(ctx, root, kicked, owner, stepSeq, joinedJobID)
			joinedJobSeq = owner.jobSeq
			if mon := observability.PrepProgressMonitorFromContext(ctx); mon != nil && joinedJobID != "" {
				unregisterWaiter = root.addProgressWaiter(joinedJobID, mon)
			}
		}
		if observe != nil && started.IsZero() {
			started = i.now()
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-settled:
		case <-tick:
			activity.show(ctx)
			tick = i.after(credentialWaitShown)
		}
	}
}

// settledLocked reports whether root was read in full and no known change waits
// to be read. Evidence.Confirm then decides whether that is current. It requires
// the index lock.
func (root *credentialRoot) settledLocked() bool {
	return root.ready && !root.full && root.err == nil && len(root.unconfirmed) == 0 && !root.applying
}

// blockedLocked reports a failure that only a changed file, freed capacity or a
// deliberate retry can end. It requires the index lock.
func (root *credentialRoot) blockedLocked() bool {
	switch root.failure.kind {
	case credentialFailureDenied, credentialFailureOversized, credentialFailureCapacity:
		return true
	case credentialFailureNone, credentialFailureTransient:
		return root.failure.transientExhausted
	}
	return false
}

func (root *credentialRoot) settledFailureLocked(kicked bool) error {
	if root.err == nil || !kicked && !root.blockedLocked() {
		return nil
	}
	return safeCoverageIssueForRoot(root)
}

// kickLocked schedules a root with something left to read, clearing a failure
// that another attempt may end. It requires i.mu.
func (i *credentialIndex) kickLocked(ctx context.Context, root *credentialRoot) {
	if root.running || root.withdrawn || !hasValidRootFSIdentity(root.fsIdentity()) || root.settledLocked() || root.blockedLocked() {
		return
	}
	if root.err != nil {
		root.err = nil
		root.failure.kind = credentialFailureNone
	}
	i.schedule(ctx, root)
}

func (i *credentialIndex) RetryCoverage(projectID string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, root := range i.roots {
		// An unanchored root recovers only through re-admission.
		if root.projectID != projectID || root.anchor == nil {
			continue
		}
		if root.failure.transientExhausted {
			root.err = nil
			root.failure = credentialRootFailure{}
			root.requestFull(reasonDeliberateRetry)
			i.signal(root)
		}
	}
}

// schedule starts the root's runner unless one is active. It requires i.mu.
func (i *credentialIndex) schedule(ctx context.Context, root *credentialRoot) {
	if root.running || root.withdrawn {
		return
	}
	runnerCtx := observability.WithoutPrepProgressMonitor(context.WithoutCancel(ctx))
	ctx, finish, err := i.work.Begin(runnerCtx)
	if err != nil {
		root.err = err
		root.failure.kind = credentialFailureTransient
		root.failure.transientExhausted = true
		i.signal(root)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	root.trace.jobSeq++
	root.trace.jobWorkUnits.Store(0)
	caller := observability.CallIdentityFromContext(ctx)
	ownerRole := string(caller.Role)
	if ownerRole == "" {
		ownerRole = string(observability.CallRoleBackground)
	}
	root.trace.owner = credentialJobOwner{
		jobSeq: root.trace.jobSeq,
		callID: caller.CallID,
		role:   ownerRole,
		spanID: caller.SpanID,
	}
	root.running, root.cancel = true, cancel
	go func() {
		defer finish()
		defer cancel()
		i.run(ctx, root)
	}()
}

// signal wakes the root's waiters. It requires i.mu.
func (i *credentialIndex) signal(root *credentialRoot) {
	close(root.settled)
	root.settled = make(chan struct{})
}

func (i *credentialIndex) run(ctx context.Context, root *credentialRoot) {
	for {
		i.mu.Lock()
		backoff := root.failure.pendingBackoff
		root.failure.pendingBackoff = 0
		i.mu.Unlock()
		if backoff > 0 {
			select {
			case <-i.after(backoff):
			case <-ctx.Done():
				i.mu.Lock()
				root.running, root.cancel = false, nil
				i.signal(root)
				i.mu.Unlock()
				return
			}
		}
		i.mu.Lock()
		step, ok := i.nextLocked(root)
		if !ok || ctx.Err() != nil {
			root.running, root.cancel = false, nil
			root.activeStepReason = ""
			i.signal(root)
			i.mu.Unlock()
			return
		}
		root.activeStepReason = step.reason.activity()
		root.applying = true
		i.mu.Unlock()
		err := i.apply(ctx, root, step)
		i.mu.Lock()
		i.settle(root, step, err)
		i.mu.Unlock()
	}
}

// requestFull asks for another full read. It requires the index lock.
func (root *credentialRoot) requestFull(reason credentialStepReason) {
	root.full, root.fullReason = true, reason
}

// nextLocked chooses the root's next step. It requires i.mu.
func (i *credentialIndex) nextLocked(root *credentialRoot) (credentialStep, bool) {
	switch {
	case root.withdrawn || root.err != nil:
		return credentialStep{}, false
	case !root.ready || root.full:
		reason := reasonColdAdmit
		if root.full {
			reason = root.fullReason
		}
		root.full = false
		clear(root.unconfirmed)
		i.order++
		root.fullBegan = i.order
		return root.makeStep(true, nil, reason), true
	case len(root.unconfirmed) > 0:
		return root.makeStep(false, root.takeUnconfirmedLocked(), reasonChangedOnDisk), true
	}
	return credentialStep{}, false
}

// settle records a step's outcome. It requires i.mu.
func (i *credentialIndex) settle(root *credentialRoot, step credentialStep, err error) {
	root.applying = false
	switch {
	case err != nil:
		root.settleErrorLocked(err)
	case step.full:
		root.failure = credentialRootFailure{}
		root.ready = true
		root.passes++
	}
	i.signal(root)
}

func (root *credentialRoot) settleErrorLocked(err error) {
	root.ready = false
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// Preserve cancellation separately without consuming automatic repair budget.
		root.err = err
		return
	}
	if denied := projectroot.DeniedCoverage(root.path, err); denied != nil {
		root.failure.kind = credentialFailureDenied
		root.err = denied
		return
	}
	var oversized *credentialOversizeBlocked
	if errors.As(err, &oversized) {
		root.failure.kind = credentialFailureOversized
		root.err = oversized
		return
	}
	root.failure.kind = credentialFailureTransient
	if root.failure.transientRepairs < maxTransientRepairs {
		root.failure.transientRepairs++
		root.requestFull(reasonTransientRepair)
		root.failure.pendingBackoff = transientRepairBackoff
		root.err = nil
		return
	}
	root.failure.transientExhausted = true
	root.err = err
}

func stepResult(err error) observability.PhaseResult {
	if err == nil {
		return observability.PhaseResultOK
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return observability.PhaseResultCanceled
	}
	return observability.PhaseResultError
}

func (i *credentialIndex) apply(ctx context.Context, root *credentialRoot, step credentialStep) error {
	started := i.now()
	stats := &credentialStepStats{}
	stepCtx, stepSpan := i.startBuildSpan(ctx, root, step, stats)
	lockStarted := i.now()
	release, err := i.access.Acquire(stepCtx, root.key())
	stats.lockWaitNS.Add(max(int64(0), i.now().Sub(lockStarted).Nanoseconds()))
	if err != nil {
		durMS := max(int64(0), i.now().Sub(started).Milliseconds())
		rec := step.toRecord(root, stats, err, durMS)
		stepSpan.End(err, "lock_wait_ms", rec.Timings.LockWaitMS)
		i.recordStep(ctx, rec)
		return err
	}
	defer release()
	root.activeStats.Store(stats)
	defer root.activeStats.Store(nil)
	root.directories.Store(0)
	root.credentialFiles.Store(0)
	if step.full {
		err = i.scanner().readAll(stepCtx, root, stats)
	} else {
		err = i.scanner().reread(stepCtx, root, step.paths, stats)
	}
	if err == nil {
		i.reportWorkUnit(root, 1)
	}
	durMS := max(int64(0), i.now().Sub(started).Milliseconds())
	rec := step.toRecord(root, stats, err, durMS)
	rec.DirectoriesVisited, rec.CredentialFilesRead = root.directories.Load(), root.credentialFiles.Load()
	stepSpan.End(err)
	i.recordStep(ctx, rec)
	return err
}
