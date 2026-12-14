package sessions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/keylock"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workscope"
)

// credentialRoot is one admitted root. known belongs to the holder of the
// root's access lock; the remaining state is guarded by credentialIndex.mu.
type credentialRoot struct {
	projectID, id, path, label string
	known                      map[string]bool

	epoch                     repochange.Epoch
	validatedEpoch            repochange.Epoch
	credEpoch                 repochange.Epoch
	lossEpoch                 uint64
	incarnation               uint64
	validatedComplete         bool
	validatedStableIncomplete bool
	invalidatedRepairs        int
	failedCoverage            repochange.CredentialWatchCoverage
	ready                     bool
	validated                 time.Time
	err                       error
	full                      bool
	fullReason                string
	fullCause                 string
	fullStream                string
	queue                     []queuedCredentialEvent
	queueAge                  credentialQueueAge
	credQueue                 []queuedCredentialEvent
	credQueueAge              credentialQueueAge
	running                   bool
	// applying marks a step taken off the queue but not yet settled.
	applying        bool
	cancel          context.CancelFunc
	unregisterWatch func()
	withdrawn       bool
	passes          int
	settled         chan struct{}

	jobSeq  uint64
	stepSeq uint64
	owner   credentialJobOwner

	// Counts of the running step, read by waiters without the root's lock.
	directories, credentialFiles atomic.Int64
	activeStats                  atomic.Pointer[credentialStepStats]
}

// credentialStep waits for publication, reconciles files, or records an epoch.
type credentialStep struct {
	epoch             repochange.Epoch
	credEpoch         repochange.Epoch
	credInputEpoch    repochange.Epoch
	lossEpoch         uint64
	incarnation       uint64
	validatedComplete bool
	isCredStream      bool
	triggerStream     string
	full              bool
	paths             []string
	publication       <-chan struct{}
	inputEpoch        repochange.Epoch
	earliestEpoch     uint64
	openingEpoch      uint64
	coverage          repochange.CredentialWatchCoverage
	coverageCause     string
	producerReason    string
	selectedScope     string
	scopeCount        int
	scopeMaxDepth     int
	rootIncluded      bool
	queueSize         int
	oldestAgeMS       int64
	discardedPreCut   int
	jobSeq            uint64
	stepNumber        uint64
	ownerCallID       string
	ownerRole         string
}

type credentialIndex struct {
	files          *credentialFiles
	access         keylock.Group
	work           workscope.Group
	events         activityPublisher
	coverage       func(string) repochange.CredentialWatchCoverage
	now            func() time.Time
	after          func(time.Duration) <-chan time.Time
	startupTimeout time.Duration
	stop           func()
	onScan         func(rootPath, path string)
	onStep         func(credentialStepRecord)
	onWait         func(rootID, waitMode string)
	onPubWait      func(stream string)

	mu        sync.Mutex
	roots     map[string]*credentialRoot
	forgotten map[string]struct{}
}

func newCredentialIndex(files *credentialFiles, events activityPublisher) *credentialIndex {
	return &credentialIndex{
		files:     files,
		events:    events,
		coverage:  repochange.CredentialCoverage,
		now:       time.Now,
		after:     time.After,
		roots:     map[string]*credentialRoot{},
		forgotten: map[string]struct{}{},
	}
}

func newCredentialRoot(row db.ProjectRoots) *credentialRoot {
	return &credentialRoot{
		projectID: row.ProjectID, id: row.ID, path: row.Path, label: row.Label,
		known:   map[string]bool{},
		settled: make(chan struct{}),
	}
}

func credentialRootKey(projectID, rootID string) string { return projectID + "\x00" + rootID }

func (r *credentialRoot) key() string { return credentialRootKey(r.projectID, r.id) }

func (c *credentialFiles) indexing() bool {
	return c != nil && c.index != nil && c.harvest != nil && c.fp != nil
}

// Startup restores durable evidence and subscribes to changes; it never walks
// attached roots.
func (c *credentialFiles) startCredentialIndex() {
	if !c.indexing() {
		return
	}
	i := c.index
	stopShared := repochange.RegisterObserver(func(ctx context.Context, event repochange.Event) { i.changed(ctx, event) })
	stopCred := repochange.RegisterCredentialObserver(func(ctx context.Context, event repochange.Event) { i.credentialChanged(ctx, event) })
	i.stop = func() {
		stopShared()
		stopCred()
	}
}

func (c *credentialFiles) closeCredentialIndex(ctx context.Context) error {
	if c == nil || c.index == nil {
		return nil
	}
	c.index.work.Stop()
	if c.index.stop != nil {
		c.index.stop()
	}
	err := c.index.work.Wait(ctx)
	c.index.mu.Lock()
	var unregs []func()
	for _, root := range c.index.roots {
		if root.unregisterWatch != nil {
			unregs = append(unregs, root.unregisterWatch)
			root.unregisterWatch = nil
		}
	}
	c.index.mu.Unlock()
	for _, unreg := range unregs {
		unreg()
	}
	return err
}

// RetryCoverage explicitly clears preserved coverage failures for projectID so
// a deliberate user retry can attempt a fresh full pass on the same binding.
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
			slog.WarnContext(startCtx, "credential-file index unavailable", "project_id", projectID, "error", err)
		}
	}()
}

// Current reports whether every admitted root of the project is current without
// waiting for any build, refresh, or watcher publication.
func (c *credentialFiles) Current(ctx context.Context, projectID string) (bool, error) {
	if !c.indexing() || projectID == "" {
		return true, nil
	}
	ctx, finish, err := c.index.work.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer finish()
	return c.index.projectCurrent(ctx, projectID)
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
	for key, row := range admitted {
		root := i.roots[key]
		if root == nil || root.path != row.Path || root.withdrawn {
			i.mu.Unlock()
			return false, nil
		}
		checkRoots = append(checkRoots, root)
	}
	for key, root := range i.roots {
		if root.projectID == projectID && !root.withdrawn {
			if _, ok := admitted[key]; !ok {
				i.mu.Unlock()
				return false, nil
			}
		}
	}
	i.mu.Unlock()

	covs := make(map[*credentialRoot]repochange.CredentialWatchCoverage, len(checkRoots))
	for _, root := range checkRoots {
		covs[root] = i.sampleCoverage(root.path)
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
		return true, nil
	}
	for _, root := range checkRoots {
		if root.withdrawn || !i.currentLocked(root, covs[root]) {
			return false, nil
		}
	}
	return true, nil
}

// Await returns once every admitted root of the project is current. A waiter
// that stops early leaves the builds running. A session's wait on a root is
// shown once it has lasted credentialWaitShown.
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
	for {
		roots, err := c.index.admit(ctx, wait.ProjectID)
		if err != nil {
			return err
		}
		replaced := false
		for _, root := range roots {
			withdrawn, err := c.index.await(ctx, root, c.index.waitActivity(wait, root), shownAt, wait.ObserveRootWait)
			if err != nil {
				return err
			}
			replaced = replaced || withdrawn
		}
		if replaced {
			continue
		}
		if len(roots) <= 1 {
			return nil
		}
		current, err := c.index.projectCurrent(ctx, wait.ProjectID)
		if err != nil {
			return err
		}
		if current {
			return nil
		}
	}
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
			regs[credentialRootKey(row.ProjectID, row.ID)] = repochange.RegisterCredentialRoot(ctx, row.Path)
		}
	}
	i.revalidateDenied(admitted)
	roots := i.reconcileRootsWithRegistrations(ctx, projectID, admitted, regs)
	return roots, nil
}

func (i *credentialIndex) reconcileRoots(ctx context.Context, projectID string, admitted []db.ProjectRoots) []*credentialRoot {
	return i.reconcileRootsWithRegistrations(ctx, projectID, admitted, nil)
}

func (i *credentialIndex) reconcileRootsWithRegistrations(ctx context.Context, projectID string, admitted []db.ProjectRoots, regs map[string]func()) []*credentialRoot {
	covs := make(map[string]repochange.CredentialWatchCoverage, len(admitted))
	for _, row := range admitted {
		covs[credentialRootKey(row.ProjectID, row.ID)] = i.sampleCoverage(row.Path)
	}
	var releaseUnregs []func()
	i.mu.Lock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
		i.mu.Unlock()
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
		if root == nil || root.path != row.Path {
			replacement := newCredentialRoot(row)
			if regs != nil {
				replacement.unregisterWatch = regs[key]
				delete(regs, key)
			}
			if root != nil {
				if root.unregisterWatch != nil {
					releaseUnregs = append(releaseUnregs, root.unregisterWatch)
					root.unregisterWatch = nil
				}
				i.detach(root)
				// Both generations use the same access lock for this key.
				replacement.known = root.known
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
	for key, root := range i.roots {
		if root.projectID == projectID && !attached[key] {
			i.withdraw(ctx, root)
		}
	}
	for _, root := range roots {
		i.kickLocked(ctx, root, covs[root.key()])
	}
	i.mu.Unlock()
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

// await blocks until root is current. It reports a withdrawn root so the
// caller can admit its replacement.
func (i *credentialIndex) await(ctx context.Context, root *credentialRoot, activity *credentialWaitActivity,
	shownAt time.Time, observe func(tools.CredentialRootWait)) (withdrawn bool, err error) {
	var started time.Time
	var waitSpan *observability.PhaseSpan
	defer func() { endWaitSpan(waitSpan, withdrawn, err) }()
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
	for {
		cov := i.sampleCoverage(root.path)
		i.mu.Lock()
		if root.withdrawn {
			i.mu.Unlock()
			return true, nil
		}
		if i.currentLocked(root, cov) {
			i.mu.Unlock()
			return false, nil
		}
		if !root.running {
			var denied *projectroot.CoverageDenied
			if errors.As(root.err, &denied) {
				message := credentialCoverageMessage(denied, root.label)
				i.mu.Unlock()
				return false, &projectroot.CoverageIssue{Message: message}
			}
			if isCoverageFailure(root.err) && !coverageRestored(root.failedCoverage, cov) {
				err := root.err
				i.mu.Unlock()
				return false, fmt.Errorf("credential-file index: %w", err)
			}
			if root.err != nil && kicked {
				err := root.err
				i.mu.Unlock()
				return false, fmt.Errorf("credential-file index: %w", err)
			}
			kicked = true
			i.kickLocked(ctx, root, cov)
			i.mu.Unlock()
			continue
		}
		settled := root.settled
		i.mu.Unlock()
		if waitSpan == nil {
			waitSpan = i.newWaitSpan(ctx, root, kicked)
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

// kickLocked clears a failed pass and schedules a stale root. It requires i.mu.
func (i *credentialIndex) kickLocked(ctx context.Context, root *credentialRoot, cov repochange.CredentialWatchCoverage) {
	if root.running || root.withdrawn || i.currentLocked(root, cov) {
		return
	}
	var denied *projectroot.CoverageDenied
	if errors.As(root.err, &denied) {
		return
	}
	if isCoverageFailure(root.err) {
		if !coverageRestored(root.failedCoverage, cov) {
			return
		}
		root.invalidatedRepairs = 0
		root.full = true
	}
	root.err = nil
	i.schedule(ctx, root)
}

// RetryCoverage explicitly clears preserved coverage failures for projectID so
// a deliberate user retry can attempt a fresh full pass.
func (i *credentialIndex) RetryCoverage(projectID string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, root := range i.roots {
		if root.projectID == projectID && isCoverageFailure(root.err) {
			root.err = nil
			root.invalidatedRepairs = 0
			root.full = true
			i.signal(root)
		}
	}
}

// schedule starts the root's runner unless one is active. It requires i.mu.
func (i *credentialIndex) schedule(ctx context.Context, root *credentialRoot) {
	if root.running || root.withdrawn {
		return
	}
	ctx, finish, err := i.work.Begin(context.WithoutCancel(ctx))
	if err != nil {
		root.err = err
		i.signal(root)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	root.jobSeq++
	caller := observability.CallIdentityFromContext(ctx)
	ownerRole := string(caller.Role)
	if ownerRole == "" {
		ownerRole = string(observability.CallRoleBackground)
	}
	root.owner = credentialJobOwner{
		jobSeq: root.jobSeq,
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
		cov := i.sampleCoverage(root.path)
		i.mu.Lock()
		step, ok := i.nextLocked(root, cov)
		if !ok || ctx.Err() != nil {
			root.running, root.cancel = false, nil
			i.signal(root)
			i.mu.Unlock()
			return
		}
		if step.publication != nil {
			i.mu.Unlock()
			i.awaitPublication(ctx, root, step)
			continue
		}
		root.applying = true
		i.mu.Unlock()
		err := i.apply(ctx, root, step)
		var endCov repochange.CredentialWatchCoverage
		if err == nil && step.full {
			endCov = i.sampleCoverage(root.path)
			var startupTimer <-chan time.Time
			for endCov.Starting && endCov.Ready != nil && !endCov.Faulted && !endCov.Overflowed {
				if startupTimer == nil {
					timeout := i.startupTimeout
					if timeout <= 0 {
						timeout = credentialStartupTimeout
					}
					startupTimer = i.after(timeout)
				}
				select {
				case <-endCov.Ready:
					endCov = i.sampleCoverage(root.path)
				case <-startupTimer:
					err = errCredentialStartupTimeout
				case <-ctx.Done():
					err = ctx.Err()
				}
				if err != nil {
					break
				}
			}
		}
		i.mu.Lock()
		i.settle(root, step, endCov, err)
		i.mu.Unlock()
	}
}

// next chooses the root's next step (sampling coverage outside i.mu is the
// caller's responsibility in production; tests calling next under i.mu use the
// configured coverage callback).
func (i *credentialIndex) next(root *credentialRoot) (credentialStep, bool) {
	return i.nextLocked(root, i.sampleCoverage(root.path))
}

// nextLocked chooses the root's next step. It requires i.mu.
func (i *credentialIndex) nextLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage) (credentialStep, bool) {
	discarded := 0
	for {
		if root.withdrawn || root.err != nil {
			return credentialStep{}, false
		}
		now := i.now()
		needsCoverageRepair := root.coverageInvalid(cov, now) &&
			(cov.Faulted || cov.Overflowed || root.validatedComplete || root.validatedStableIncomplete ||
				cov.LossEpoch != root.lossEpoch || (root.incarnation != 0 && cov.Incarnation != root.incarnation))
		if !root.ready || root.full || needsCoverageRepair {
			reason, cause, trigStream := root.fullReason, root.fullCause, root.fullStream
			if reason == "" {
				reason, cause = reasonFullRequested, "full_requested"
				if !root.ready && root.passes == 0 {
					reason, cause = reasonColdAdmit, "cold"
				} else if needsCoverageRepair {
					reason, cause = reasonCoverageExpired, "expired"
				}
			}
			if trigStream == "" {
				trigStream = "shared"
			}
			qSize, oldestMS := len(root.queue), root.queueAge.oldestAgeMS(now)
			root.full, root.fullReason, root.fullCause, root.fullStream = false, "", "", ""
			epoch := repochange.CurrentEpoch(root.path)
			credEpoch := repochange.CurrentCredentialEpoch(root.path)
			root.queue = slices.DeleteFunc(root.queue, func(item queuedCredentialEvent) bool {
				drop := eventEpoch(item.event).BootID == epoch.BootID && item.event.WorktreeEpoch <= epoch.Value
				if drop {
					root.queueAge.remove(item.ageSeq)
					discarded++
				}
				return drop
			})
			root.credQueue = slices.DeleteFunc(root.credQueue, func(item queuedCredentialEvent) bool {
				drop := eventEpoch(item.event).BootID == credEpoch.BootID && item.event.WorktreeEpoch <= credEpoch.Value
				if drop {
					root.credQueueAge.remove(item.ageSeq)
					discarded++
				}
				return drop
			})
			step := root.makeStep(epoch, true, nil, nil, cov, cause, reason, epoch.Value, 0, qSize, oldestMS, discarded)
			step.credInputEpoch = root.credEpoch
			step.credEpoch = credEpoch
			step.triggerStream = trigStream
			step.lossEpoch = cov.LossEpoch
			step.incarnation = cov.Incarnation
			step.validatedComplete = cov.Complete
			return step, true
		}
		if step, ok, retry := i.nextCredentialStreamStepLocked(root, cov, now); ok || retry {
			if retry {
				continue
			}
			return step, true
		}
		if len(root.queue) == 0 {
			if repochange.EpochCurrent(root.path, root.epoch) {
				return credentialStep{}, false
			}
			if pub := repochange.PublicationAfter(root.path, root.epoch); pub != nil {
				return root.makeStep(root.epoch, false, nil, pub, cov, "publication_wait", reasonPublicationWait, root.epoch.Value, 0, 0, 0, discarded), true
			}
			root.full, root.fullReason, root.fullCause = true, reasonEpochMismatch, "gap"
			continue
		}
		qSize, oldestMS := len(root.queue), root.queueAge.oldestAgeMS(now)
		item := root.queue[0]
		event := item.event
		epoch := eventEpoch(event)
		if epoch.BootID == root.epoch.BootID && epoch.Value <= root.epoch.Value {
			root.queueAge.remove(item.ageSeq)
			root.queue = root.queue[1:]
			discarded++
			continue
		}
		if !event.ContiguousAfter(root.epoch) {
			if pub := repochange.PublicationAfter(root.path, root.epoch); pub != nil {
				return root.makeStep(root.epoch, false, nil, pub, cov, "gap", reasonEpochGap, root.epoch.Value, 0, qSize, oldestMS, discarded), true
			}
			root.queueAge.remove(item.ageSeq)
			root.queue = root.queue[1:]
			root.full, root.fullReason, root.fullCause = true, reasonEpochGap, "gap"
			continue
		}
		root.queueAge.remove(item.ageSeq)
		root.queue = root.queue[1:]
		earliest := event.FirstWorktreeEpoch
		if earliest == 0 {
			earliest = epoch.Value
		}
		reason := producerReasonForEvent(event)
		switch {
		case event.Kind == repochange.IndexChanged:
			return root.makeStep(epoch, false, nil, nil, cov, "index_only", reason, earliest, event.OpenedEpoch, qSize, oldestMS, discarded), true
		case event.Kind == repochange.HeadMoved && cov.Complete:
			// The watcher delivers the changed worktree paths as their own events.
			return root.makeStep(epoch, false, nil, nil, cov, "head_covered", reason, earliest, event.OpenedEpoch, qSize, oldestMS, discarded), true
		case event.Kind == repochange.WorktreeChanged && hasResyncChange(event):
			if opening, ok := canSuppressOpeningLocked(root, event, cov); ok {
				return root.makeStep(epoch, false, nil, nil, cov, "opening_suppressed", reason, earliest, opening.Epoch.Value, qSize, oldestMS, discarded), true
			}
			root.full, root.fullReason, root.fullCause = true, reason, "resync"
			continue
		case event.Kind == repochange.WorktreeChanged && len(event.Paths) > 0:
			return root.makeStep(epoch, false, event.Paths, nil, cov, "worktree_delta", reason, earliest, event.OpenedEpoch, qSize, oldestMS, discarded), true
		}
		root.full, root.fullReason, root.fullCause = true, reason, "full_requested"
	}
}

func (i *credentialIndex) nextCredentialStreamStepLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage, now time.Time) (credentialStep, bool, bool) {
	discarded := 0
	for len(root.credQueue) > 0 {
		qSize, oldestMS := len(root.credQueue), root.credQueueAge.oldestAgeMS(now)
		item := root.credQueue[0]
		event := item.event
		epoch := eventEpoch(event)
		if epoch.BootID == root.credEpoch.BootID && epoch.Value <= root.credEpoch.Value {
			root.credQueueAge.remove(item.ageSeq)
			root.credQueue = root.credQueue[1:]
			discarded++
			continue
		}
		if !event.ContiguousAfter(root.credEpoch) {
			if publication := repochange.CredentialPublicationAfter(root.path, root.credEpoch); publication != nil {
				return root.makeCredentialStep(root.credEpoch, nil, publication, cov, "gap", reasonEpochGap, root.credEpoch.Value, 0, qSize, oldestMS, discarded), true, false
			}
			root.credQueueAge.remove(item.ageSeq)
			root.credQueue = root.credQueue[1:]
			root.full, root.fullReason, root.fullCause, root.fullStream = true, reasonEpochGap, "gap", "credential"
			return credentialStep{}, false, true
		}
		root.credQueueAge.remove(item.ageSeq)
		root.credQueue = root.credQueue[1:]
		earliest := event.FirstWorktreeEpoch
		if earliest == 0 {
			earliest = epoch.Value
		}
		reason := producerReasonForEvent(event)
		if event.Kind == repochange.WorktreeChanged && !hasResyncChange(event) && len(event.Paths) > 0 {
			return root.makeCredentialStep(epoch, event.Paths, nil, cov, "credential_delta", reason, earliest, event.OpenedEpoch, qSize, oldestMS, discarded), true, false
		}
		root.full, root.fullReason, root.fullCause, root.fullStream = true, reason, "full_requested", "credential"
		return credentialStep{}, false, true
	}
	if !repochange.CredentialEpochCurrent(root.path, root.credEpoch) {
		if publication := repochange.CredentialPublicationAfter(root.path, root.credEpoch); publication != nil {
			return root.makeCredentialStep(root.credEpoch, nil, publication, cov, "publication_wait", reasonPublicationWait, root.credEpoch.Value, 0, 0, 0, discarded), true, false
		}
		root.full, root.fullReason, root.fullCause, root.fullStream = true, reasonEpochMismatch, "gap", "credential"
		return credentialStep{}, false, true
	}
	return credentialStep{}, false, false
}

// settle records a step's outcome. It requires i.mu.
func (i *credentialIndex) settle(root *credentialRoot, step credentialStep, endCov repochange.CredentialWatchCoverage, err error) {
	root.applying = false
	if err != nil {
		if errors.Is(err, errCredentialStartupTimeout) {
			root.failedCoverage = endCov
			root.err = errCredentialCoverageUnavailable
			root.ready = false
			i.signal(root)
			return
		}
		if denied := projectroot.DeniedCoverage(root.path, err); denied != nil {
			err = denied
		}
		root.err, root.ready = err, false
	} else if step.full {
		lossDuring := scanLossOccurred(step, endCov)
		unavailable := !endCov.Complete && !endCov.StableIncomplete
		if lossDuring || unavailable {
			root.invalidatedRepairs++
			root.ready = false
			if root.invalidatedRepairs >= maxInvalidatedRepairs {
				root.failedCoverage = endCov
				if lossDuring {
					root.err = errCredentialCoverageLost
				} else {
					root.err = errCredentialCoverageUnavailable
				}
			} else {
				root.full = true
			}
			i.signal(root)
			return
		}
		root.invalidatedRepairs = 0
		root.failedCoverage = repochange.CredentialWatchCoverage{}
		root.epoch = step.epoch
		root.validatedEpoch = step.epoch
		root.credEpoch = step.credEpoch
		root.lossEpoch = endCov.LossEpoch
		root.incarnation = endCov.Incarnation
		root.validatedComplete = endCov.Complete
		root.validatedStableIncomplete = endCov.StableIncomplete
		root.ready, root.validated = true, i.now()
		root.passes++
	} else if step.isCredStream {
		root.credEpoch = step.credEpoch
	} else {
		root.epoch = step.epoch
	}
	i.signal(root)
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
	if !step.full && len(step.paths) == 0 {
		rec := step.toRecord(root, nil, 0, nil, 0)
		slog.DebugContext(ctx, "credential index phase", append([]any{"phase", "credential_build", "state", string(observability.PhaseStateCompleted), "result", string(rec.Result), "build_ms", int64(0), "failed", false}, rec.slogAttrs()...)...)
		i.recordStep(rec)
		return nil
	}
	// Record input epoch, selected scope, and producer reason before resetting counters.
	stepCtx, stepSpan := i.startBuildSpan(ctx, root, step, stats)
	lockStarted := i.now()
	release, err := i.access.Acquire(stepCtx, root.key())
	stats.lockWaitNS.Add(max(int64(0), i.now().Sub(lockStarted).Nanoseconds()))
	if err != nil {
		durMS := max(int64(0), i.now().Sub(started).Milliseconds())
		rec := step.toRecord(root, stats, 0, err, durMS)
		stepSpan.End(err, "lock_wait_ms", rec.Timings.LockWaitMS)
		i.recordStep(rec)
		return err
	}
	defer release()
	root.activeStats.Store(stats)
	defer root.activeStats.Store(nil)
	root.directories.Store(0)
	root.credentialFiles.Store(0)
	paths := step.paths
	if step.full {
		paths = []string{"."}
	}
	err = i.refresh(stepCtx, root, paths, stats)
	durMS := max(int64(0), i.now().Sub(started).Milliseconds())
	rec := step.toRecord(root, stats, 0, err, durMS)
	stepSpan.End(err, "enumerations", rec.Counts.Enumerations, "directories", rec.Counts.Directories, "credential_candidates", rec.Counts.Candidates, "credential_bytes", rec.Counts.Bytes, "seed_ms", rec.Timings.SeedMS, "harvest_ms", rec.Timings.HarvestMS, "publication_wait_ms", rec.Timings.PublicationWaitMS)
	slog.DebugContext(ctx, "credential index phase", append([]any{
		"phase", "credential_build", "build_ms", durMS, "failed", err != nil, "result", string(rec.Result),
		"directories_visited", root.directories.Load(), "credential_files_read", root.credentialFiles.Load(),
	}, rec.slogAttrs()...)...)
	i.recordStep(rec)
	return err
}

func eventEpoch(event repochange.Event) repochange.Epoch {
	return repochange.Epoch{BootID: event.EpochBootID, Value: event.WorktreeEpoch}
}

// changed queues a shared-stream watcher event for every admitted root it names.
func (i *credentialIndex) changed(ctx context.Context, event repochange.Event) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, root := range i.roots {
		// A root that is neither ready nor building gets a full pass at its next admission.
		if !root.ready && !root.running || !sameCredentialRootDir(root.path, event.ProjectDir) {
			continue
		}
		at, _ := slices.BinarySearchFunc(root.queue, event.WorktreeEpoch, func(queued queuedCredentialEvent, value uint64) int {
			return compareUint(queued.event.WorktreeEpoch, value)
		})
		now := i.now()
		seq := root.queueAge.push(now)
		root.queue = slices.Insert(root.queue, at, queuedCredentialEvent{event: event, queuedAt: now, ageSeq: seq})
		i.schedule(ctx, root)
	}
}

// credentialChanged queues a credential-only boundary event for every admitted root it names.
func (i *credentialIndex) credentialChanged(ctx context.Context, event repochange.Event) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, root := range i.roots {
		if !root.ready && !root.running || !sameCredentialRootDir(root.path, event.ProjectDir) {
			continue
		}
		at, _ := slices.BinarySearchFunc(root.credQueue, event.WorktreeEpoch, func(queued queuedCredentialEvent, value uint64) int {
			return compareUint(queued.event.WorktreeEpoch, value)
		})
		now := i.now()
		seq := root.credQueueAge.push(now)
		root.credQueue = slices.Insert(root.credQueue, at, queuedCredentialEvent{event: event, queuedAt: now, ageSeq: seq})
		i.schedule(ctx, root)
	}
}

func sameCredentialRootDir(left, right string) bool {
	if filepath.Clean(left) == filepath.Clean(right) {
		return true
	}
	leftCanonical := gitrepo.CanonicalDir(left)
	return leftCanonical != "" && leftCanonical == gitrepo.CanonicalDir(right)
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// withdraw stops a root's work and retires its bindings in the background. It
// requires i.mu.
func (i *credentialIndex) withdraw(ctx context.Context, root *credentialRoot) {
	i.detach(root)
	ctx, finish, err := i.work.Begin(context.WithoutCancel(ctx))
	if err != nil {
		return
	}
	go func() {
		defer finish()
		defer i.unregisterRoot(root)
		if err := i.retire(ctx, root); err != nil && !errors.Is(err, context.Canceled) {
			slog.WarnContext(ctx, "credential-file evidence retirement failed", "project_id", root.projectID, "root_id", root.id, "error", err)
		}
	}()
}

// detach removes a root from the index and cancels its runner. It requires i.mu.
func (i *credentialIndex) detach(root *credentialRoot) {
	root.withdrawn = true
	if root.cancel != nil {
		root.cancel()
	}
	if i.roots[root.key()] == root {
		delete(i.roots, root.key())
	}
	i.signal(root)
}
