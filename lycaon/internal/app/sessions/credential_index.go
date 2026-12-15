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

	epoch      repochange.Epoch
	ready      bool
	validated  time.Time
	err        error
	full       bool
	fullReason string
	fullCause  string
	queue      []queuedCredentialEvent
	queueAge   credentialQueueAge
	running    bool
	// applying marks a step taken off the queue but not yet settled.
	applying  bool
	cancel    context.CancelFunc
	withdrawn bool
	passes    int
	settled   chan struct{}

	jobSeq     uint64
	stepSeq    uint64
	owner      credentialJobOwner
	lifetimeID uint64

	// Counts of the running step, read by waiters without the root's lock.
	directories, credentialFiles atomic.Int64
	jobCompletedUnits            atomic.Int64
	activeStats                  atomic.Pointer[credentialStepStats]

	waitersMu  sync.Mutex
	nextWaiter uint64
	waiters    map[uint64]credentialProgressWaiter
}

// credentialStep waits for publication, reconciles files, or records an epoch.
type credentialStep struct {
	epoch           repochange.Epoch
	full            bool
	paths           []string
	publication     <-chan struct{}
	inputEpoch      repochange.Epoch
	earliestEpoch   uint64
	openingEpoch    uint64
	coverage        repochange.WatchCoverage
	coverageCause   string
	producerReason  string
	selectedScope   string
	scopeCount      int
	scopeMaxDepth   int
	rootIncluded    bool
	queueSize       int
	oldestAgeMS     int64
	discardedPreCut int
	jobSeq          uint64
	stepNumber      uint64
	ownerCallID     string
	ownerRole       string
}

type credentialIndex struct {
	files         *credentialFiles
	access        keylock.Group
	work          workscope.Group
	events        activityPublisher
	coverage      func(string) repochange.WatchCoverage
	now           func() time.Time
	after         func(time.Duration) <-chan time.Time
	stop          func()
	onScan        func(rootPath, path string)
	onStep        func(credentialStepRecord)
	onWait        func(rootID, waitMode string)
	onWaitEntered func(rootID, callID, waitMode, joinedJobID string, owner credentialJobOwner)

	mu        sync.Mutex
	roots     map[string]*credentialRoot
	forgotten map[string]struct{}
}

func newCredentialIndex(files *credentialFiles, events activityPublisher) *credentialIndex {
	return &credentialIndex{
		files:     files,
		events:    events,
		coverage:  repochange.Coverage,
		now:       time.Now,
		after:     time.After,
		roots:     map[string]*credentialRoot{},
		forgotten: map[string]struct{}{},
	}
}

func newCredentialRoot(row db.ProjectRoots) *credentialRoot {
	return &credentialRoot{
		projectID: row.ProjectID, id: row.ID, path: row.Path, label: row.Label,
		lifetimeID: nextCredentialRootLifetime.Add(1),
		known:      map[string]bool{},
		settled:    make(chan struct{}),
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
	i.stop = repochange.RegisterObserver(func(ctx context.Context, event repochange.Event) { i.changed(ctx, event) })
}

func (c *credentialFiles) closeCredentialIndex(ctx context.Context) error {
	if c == nil || c.index == nil {
		return nil
	}
	c.index.work.Stop()
	if c.index.stop != nil {
		c.index.stop()
	}
	return c.index.work.Wait(ctx)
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
	defer i.mu.Unlock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
		return true, nil
	}
	for key, row := range admitted {
		root := i.roots[key]
		if root == nil || root.path != row.Path || root.withdrawn || !i.current(root) {
			return false, nil
		}
	}
	for key, root := range i.roots {
		if root.projectID == projectID && !root.withdrawn {
			if _, ok := admitted[key]; !ok {
				return false, nil
			}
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
		if !replaced {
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
	for _, row := range rows {
		if !confine.PathObservationRestricted(row.Path) {
			admitted = append(admitted, row)
			// The watcher binds before any pass reads its epoch.
			repochange.EnsureRoot(ctx, row.Path)
		}
	}
	i.revalidateDenied(admitted)
	return i.reconcileRoots(ctx, projectID, admitted), nil
}

func (i *credentialIndex) reconcileRoots(ctx context.Context, projectID string, admitted []db.ProjectRoots) []*credentialRoot {
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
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
			if root != nil {
				i.detach(root)
				// Both generations use the same access lock for this key.
				replacement.known = root.known
			}
			root = replacement
			i.roots[key] = root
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
		i.kick(ctx, root)
	}
	return roots
}

// await blocks until root is current. It reports a withdrawn root so the
// caller can admit its replacement.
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
	for {
		i.mu.Lock()
		if root.withdrawn {
			i.mu.Unlock()
			return true, nil
		}
		if i.current(root) {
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
			if root.err != nil && kicked {
				err := root.err
				i.mu.Unlock()
				return false, fmt.Errorf("credential-file index: %w", err)
			}
			kicked = true
			i.kick(ctx, root)
			i.mu.Unlock()
			continue
		}
		settled := root.settled
		owner := root.owner
		stepSeq := root.stepSeq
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
			if i.onWaitEntered != nil {
				i.onWaitEntered(root.id, observability.CallIdentityFromContext(ctx).CallID, waitModeForCall(ctx, kicked, owner), joinedJobID, owner)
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

// current requires i.mu.
func (i *credentialIndex) current(root *credentialRoot) bool {
	return root.ready && root.err == nil && len(root.queue) == 0 && !root.applying &&
		!root.coverageExpired(i.coverage(root.path), i.now()) &&
		repochange.EpochCurrent(root.path, root.epoch)
}

func (r *credentialRoot) coverageExpired(coverage repochange.WatchCoverage, now time.Time) bool {
	return !coverage.Complete && now.Sub(r.validated) >= repochange.CoverageRevalidationInterval
}

// kick clears a failed pass and schedules a stale root. It requires i.mu.
func (i *credentialIndex) kick(ctx context.Context, root *credentialRoot) {
	if root.running || root.withdrawn || i.current(root) {
		return
	}
	var denied *projectroot.CoverageDenied
	if errors.As(root.err, &denied) {
		return
	}
	root.err = nil
	i.schedule(ctx, root)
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
		i.signal(root)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	root.jobSeq++
	root.jobCompletedUnits.Store(0)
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
		i.mu.Lock()
		step, ok := i.next(root)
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
		i.mu.Lock()
		i.settle(root, step, err)
		i.mu.Unlock()
	}
}

// next chooses the root's next step. It requires i.mu.
func (i *credentialIndex) next(root *credentialRoot) (credentialStep, bool) {
	discarded := 0
	for {
		if root.withdrawn || root.err != nil {
			return credentialStep{}, false
		}
		now := i.now()
		cov := i.coverage(root.path)
		expired := root.coverageExpired(cov, now)
		if !root.ready || root.full || expired {
			reason, cause := root.fullReason, root.fullCause
			if reason == "" {
				reason, cause = reasonFullRequested, "full_requested"
				if !root.ready && root.passes == 0 {
					reason, cause = reasonColdAdmit, "cold"
				} else if expired {
					reason, cause = reasonCoverageExpired, "expired"
				}
			}
			qSize, oldestMS := len(root.queue), root.queueAge.oldestAgeMS(now)
			root.full, root.fullReason, root.fullCause = false, "", ""
			epoch := repochange.CurrentEpoch(root.path)
			root.queue = slices.DeleteFunc(root.queue, func(item queuedCredentialEvent) bool {
				drop := eventEpoch(item.event).BootID == epoch.BootID && item.event.WorktreeEpoch <= epoch.Value
				if drop {
					root.queueAge.remove(item.ageSeq)
					discarded++
				}
				return drop
			})
			return root.makeStep(epoch, true, nil, nil, cov, cause, reason, epoch.Value, 0, qSize, oldestMS, discarded), true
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
		case event.Kind == repochange.WorktreeChanged && len(event.Paths) > 0:
			return root.makeStep(epoch, false, event.Paths, nil, cov, "worktree_delta", reason, earliest, event.OpenedEpoch, qSize, oldestMS, discarded), true
		}
		root.full, root.fullReason, root.fullCause = true, reason, "full_requested"
	}
}

// settle records a step's outcome. It requires i.mu.
func (i *credentialIndex) settle(root *credentialRoot, step credentialStep, err error) {
	root.applying = false
	if err != nil {
		if denied := projectroot.DeniedCoverage(root.path, err); denied != nil {
			err = denied
		}
		root.err, root.ready = err, false
	} else {
		root.epoch = step.epoch
		if step.full {
			root.ready, root.validated = true, i.now()
			root.passes++
		}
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
		root.notifyWorkUnit(step.jobSeq, root.jobCompletedUnits.Add(1))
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
	err = i.refresh(stepCtx, root, step.jobSeq, paths, stats)
	if err == nil {
		root.notifyWorkUnit(step.jobSeq, root.jobCompletedUnits.Add(1))
	}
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

// changed queues a watcher event for every admitted root it names.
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
