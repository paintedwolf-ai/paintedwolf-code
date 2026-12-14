package sessions

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
	"github.com/lycaon/lycaon/pkg/api"
)

// credentialRootCounters reports separated work counts for one root lifetime.
type credentialRootCounters struct {
	BaselinePasses      int64
	RepairPasses        int64
	ScopeSteps          int64
	EpochOnlySteps      int64
	TotalDirectories    int64
	TotalCandidateOpens int64
}

type credentialFullRequest struct {
	reason string
	cause  string
	stream string
}

type credentialRootTrace struct {
	jobSeq  uint64
	stepSeq uint64
	owner   credentialJobOwner
}

type credentialRootFailure struct {
	kind               credentialFailureKind
	transientRepairs   int
	transientExhausted bool
	pendingBackoff     time.Duration
}

type credentialRootWorkCounts struct {
	baselinePasses      int64
	repairPasses        int64
	scopeSteps          int64
	epochOnlySteps      int64
	totalDirectories    atomic.Int64
	totalCandidateOpens atomic.Int64
}

// credentialRoot is one admitted root. known belongs to the holder of the
// root's access lock; the remaining state is guarded by credentialIndex.mu.
type credentialRoot struct {
	projectID, id, path, label string
	fsIdentity                 fs.FileInfo
	known                      map[string]bool
	committedKnown             map[string]struct{}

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
	failure                   credentialRootFailure
	full                      bool
	fullReq                   credentialFullRequest
	pending                   credentialPendingStream
	credPending               credentialPendingStream
	running                   bool
	// applying marks a step taken off the queue but not yet settled.
	applying         bool
	cancel           context.CancelFunc
	unregisterWatch  func()
	withdrawn        bool
	passes           int
	counts           credentialRootWorkCounts
	settled          chan struct{}
	trace            credentialRootTrace
	activeStepReason api.CredentialIndexingStepReason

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
	files            *credentialFiles
	access           keylock.Group
	work             workscope.Group
	events           activityPublisher
	coverage         func(string) repochange.CredentialWatchCoverage
	now              func() time.Time
	after            func(time.Duration) <-chan time.Time
	startupTimeout   time.Duration
	transientBackoff time.Duration
	stop             func()
	onScan           func(rootPath, path string)
	onAnchoredHook   func(stage, rel string)
	onSampleCurrent  func(rootID string)
	onStep           func(credentialStepRecord)
	onWait           func(rootID, waitMode string)
	onPubWait        func(stream string)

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

func newCredentialRoot(row db.ProjectRoots, fsIdentity fs.FileInfo) *credentialRoot {
	r := &credentialRoot{
		projectID:      row.ProjectID,
		id:             row.ID,
		path:           row.Path,
		label:          row.Label,
		fsIdentity:     fsIdentity,
		known:          map[string]bool{},
		committedKnown: map[string]struct{}{},
		settled:        make(chan struct{}),
	}
	if !hasValidRootFSIdentity(fsIdentity) {
		r.fsIdentity = nil
		r.err = errCredentialRootIdentityChanged
		r.failure.kind = credentialFailureTransient
		r.failure.transientExhausted = true
	}
	return r
}

func hasValidRootFSIdentity(info fs.FileInfo) bool {
	return info != nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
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

func (r *credentialRoot) countersLocked() credentialRootCounters {
	return credentialRootCounters{
		BaselinePasses:      r.counts.baselinePasses,
		RepairPasses:        r.counts.repairPasses,
		ScopeSteps:          r.counts.scopeSteps,
		EpochOnlySteps:      r.counts.epochOnlySteps,
		TotalDirectories:    r.counts.totalDirectories.Load(),
		TotalCandidateOpens: r.counts.totalCandidateOpens.Load(),
	}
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

// RetryCoverage explicitly clears preserved coverage or transient failures for
// projectID so a deliberate user retry can attempt a fresh full pass.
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

	sampled := make(map[string]*credentialRoot, len(checkRoots))
	covs := make(map[*credentialRoot]repochange.CredentialWatchCoverage, len(checkRoots))
	infos := make(map[*credentialRoot]fs.FileInfo, len(checkRoots))
	for _, root := range checkRoots {
		sampled[root.key()] = root
		covs[root] = i.sampleCoverage(root.path)
		if info, statErr := os.Lstat(root.path); statErr == nil && hasValidRootFSIdentity(info) {
			infos[root] = info
		}
		if i.onSampleCurrent != nil {
			i.onSampleCurrent(root.id)
		}
	}
	// Re-sample coverage on multi-root projects so a watcher health change on an
	// earlier root during multi-root sampling cannot be hidden by its earlier sample.
	if len(checkRoots) > 1 {
		for _, root := range checkRoots {
			if !sameSampledCoverage(covs[root], i.sampleCoverage(root.path)) {
				return false, nil
			}
		}
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
		return true, nil
	}
	// Revalidate the full current membership and lifetime set for projectID,
	// including any roots added or replaced while i.mu was released.
	liveCount := 0
	for key, root := range i.roots {
		if root.projectID != projectID || root.withdrawn {
			continue
		}
		liveCount++
		if sampled[key] != root {
			return false, nil
		}
	}
	if liveCount != len(checkRoots) {
		return false, nil
	}
	for _, root := range checkRoots {
		if i.roots[root.key()] != root || root.withdrawn || !sameRootFSIdentity(root.fsIdentity, infos[root]) || !i.currentLocked(root, covs[root]) {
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
		// Recheck root membership and all relevant epochs together after waiting.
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
	i.revalidateBlocked(admitted)
	roots := i.reconcileRootsWithRegistrations(ctx, projectID, admitted, regs)
	return roots, nil
}

func (i *credentialIndex) reconcileRootsWithRegistrations(ctx context.Context, projectID string, admitted []db.ProjectRoots, regs map[string]func()) []*credentialRoot {
	covs := make(map[string]repochange.CredentialWatchCoverage, len(admitted))
	infos := make(map[string]fs.FileInfo, len(admitted))
	for _, row := range admitted {
		key := credentialRootKey(row.ProjectID, row.ID)
		covs[key] = i.sampleCoverage(row.Path)
		if info, err := os.Lstat(row.Path); err == nil && hasValidRootFSIdentity(info) {
			infos[key] = info
		}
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
		needsReplace := root == nil || root.path != row.Path
		if !needsReplace {
			currentInfo := infos[key]
			switch {
			case root.fsIdentity != nil && currentInfo != nil && !os.SameFile(root.fsIdentity, currentInfo):
				// A different directory now occupies the same path: start a fresh lifetime.
				needsReplace = true
			case root.fsIdentity == nil && currentInfo != nil:
				// Previously missing/inaccessible root now exists: start a fresh lifetime.
				needsReplace = true
			case root.fsIdentity != nil && currentInfo == nil && root.err == nil:
				// Previously healthy root disappeared or became inaccessible: invalidate once
				// without repeatedly replacing an already-failed root.
				root.ready = false
				root.full = true
				root.fullReq = credentialFullRequest{reason: reasonFullRequested, cause: "root_identity_lost"}
			}
		}
		if needsReplace {
			replacement := newCredentialRoot(row, infos[key])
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
	probed := false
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
			if issue := i.settledFailureLocked(root, cov, kicked); issue != nil {
				i.mu.Unlock()
				return false, issue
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

func (i *credentialIndex) settledFailureLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage, kicked bool) error {
	if root.err == nil {
		return nil
	}
	switch root.failure.kind {
	case credentialFailureDenied, credentialFailureOversized:
		return safeCoverageIssueForRoot(root)
	case credentialFailureCoverage:
		if !coverageRestored(root.failedCoverage, cov) {
			return safeCoverageIssueForRoot(root)
		}
		return nil
	case credentialFailureTransient:
		if root.failure.transientExhausted || kicked {
			return safeCoverageIssueForRoot(root)
		}
		return nil
	default:
		if kicked {
			return safeCoverageIssueForRoot(root)
		}
		return nil
	}
}

// kickLocked clears a recoverable failed pass and schedules a stale root.
// Blocked (denied/oversized), unrecovered coverage, and exhausted transient
// episodes are never reset by normal callers. Requires i.mu.
func (i *credentialIndex) kickLocked(ctx context.Context, root *credentialRoot, cov repochange.CredentialWatchCoverage) {
	if root.running || root.withdrawn || !hasValidRootFSIdentity(root.fsIdentity) || i.currentLocked(root, cov) {
		return
	}
	switch root.failure.kind {
	case credentialFailureDenied, credentialFailureOversized:
		return
	case credentialFailureCoverage:
		if !coverageRestored(root.failedCoverage, cov) {
			return
		}
		root.invalidatedRepairs = 0
		root.failure.kind = credentialFailureNone
		root.err = nil
		root.full = true
	case credentialFailureTransient:
		if root.failure.transientExhausted {
			return
		}
	}
	if root.err != nil {
		root.err = nil
		root.failure.kind = credentialFailureNone
	}
	i.schedule(ctx, root)
}

// RetryCoverage explicitly clears preserved coverage or exhausted transient
// failures for projectID so a deliberate user retry can attempt a fresh full pass.
func (i *credentialIndex) RetryCoverage(projectID string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, root := range i.roots {
		if root.projectID != projectID {
			continue
		}
		if root.failure.kind == credentialFailureCoverage || root.failure.transientExhausted || isCoverageFailure(root.err) {
			root.err = nil
			root.failure = credentialRootFailure{}
			root.invalidatedRepairs = 0
			root.full = true
			root.fullReq = credentialFullRequest{reason: reasonFullRequested, cause: "deliberate_retry"}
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
		root.failure.kind = credentialFailureTransient
		root.failure.transientExhausted = true
		i.signal(root)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	root.trace.jobSeq++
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
		cov := i.sampleCoverage(root.path)
		i.mu.Lock()
		step, ok := i.nextLocked(root, cov)
		if !ok || ctx.Err() != nil {
			root.running, root.cancel = false, nil
			root.activeStepReason = ""
			i.signal(root)
			i.mu.Unlock()
			return
		}
		if step.publication != nil {
			root.activeStepReason = api.CredentialIndexingStepReasonPublicationWait
			i.mu.Unlock()
			i.awaitPublication(ctx, root, step)
			continue
		}
		root.activeStepReason = stepReasonForActivity(step)
		root.applying = true
		i.mu.Unlock()
		err := i.apply(ctx, root, step)
		var endCov repochange.CredentialWatchCoverage
		if err == nil && step.full {
			endCov, err = i.awaitFullStartupCoverage(ctx, root)
		}
		i.mu.Lock()
		i.settle(root, step, endCov, err)
		i.mu.Unlock()
	}
}

func (i *credentialIndex) awaitFullStartupCoverage(ctx context.Context, root *credentialRoot) (repochange.CredentialWatchCoverage, error) {
	endCov := i.sampleCoverage(root.path)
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
			return endCov, errCredentialStartupTimeout
		case <-ctx.Done():
			return endCov, ctx.Err()
		}
	}
	return endCov, nil
}

// nextLocked chooses the root's next finite batch step. It requires i.mu.
func (i *credentialIndex) nextLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage) (credentialStep, bool) {
	for {
		if root.withdrawn || root.err != nil {
			return credentialStep{}, false
		}
		now := i.now()
		needsCoverageRepair := root.coverageInvalid(cov, now) &&
			(cov.Faulted || cov.Overflowed || root.validatedComplete || root.validatedStableIncomplete ||
				cov.LossEpoch != root.lossEpoch || (root.incarnation != 0 && cov.Incarnation != root.incarnation))
		if !root.ready || root.full || needsCoverageRepair {
			return i.nextFullStepLocked(root, cov, now, needsCoverageRepair), true
		}
		if step, ok, retry := i.nextStreamStepLocked(root, &root.credPending, root.credEpoch, cov, true, now); ok || retry {
			if retry {
				continue
			}
			return step, true
		}
		if step, ok, retry := i.nextStreamStepLocked(root, &root.pending, root.epoch, cov, false, now); ok || retry {
			if retry {
				continue
			}
			return step, true
		}
		return credentialStep{}, false
	}
}

func (i *credentialIndex) nextFullStepLocked(root *credentialRoot, cov repochange.CredentialWatchCoverage, now time.Time, needsCoverageRepair bool) credentialStep {
	reason, cause, trigStream := root.fullReq.reason, root.fullReq.cause, root.fullReq.stream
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
	qSize := root.pending.len() + root.credPending.len()
	oldestMS := max(root.pending.oldestAgeMS(now), root.credPending.oldestAgeMS(now))
	root.full, root.fullReq = false, credentialFullRequest{}
	epoch := repochange.CurrentEpoch(root.path)
	credEpoch := repochange.CurrentCredentialEpoch(root.path)
	discarded := root.pending.discardUpTo(epoch) + root.credPending.discardUpTo(credEpoch)
	step := root.makeStep(epoch, true, nil, nil, cov, cause, reason, epoch.Value, 0, qSize, oldestMS, discarded)
	step.credInputEpoch = root.credEpoch
	step.credEpoch = credEpoch
	step.triggerStream = trigStream
	step.lossEpoch = cov.LossEpoch
	step.incarnation = cov.Incarnation
	step.validatedComplete = cov.Complete
	return step
}

func (i *credentialIndex) nextStreamStepLocked(
	root *credentialRoot,
	stream *credentialPendingStream,
	prior repochange.Epoch,
	cov repochange.CredentialWatchCoverage,
	isCredStream bool,
	now time.Time,
) (credentialStep, bool, bool) {
	frozen := freezeContiguousBatchLocked(root, stream, prior, cov, isCredStream, now)
	switch frozen.kind {
	case frozenNone:
		if isCredStream {
			if repochange.CredentialEpochCurrent(root.path, prior) {
				return credentialStep{}, false, false
			}
			if pub := repochange.CredentialPublicationAfter(root.path, prior); pub != nil {
				return root.makeCredentialStep(prior, nil, pub, cov, "publication_wait", reasonPublicationWait, prior.Value, 0, 0, 0, frozen.discarded), true, false
			}
			root.full, root.fullReq = true, credentialFullRequest{reason: reasonEpochMismatch, cause: "gap", stream: "credential"}
			return credentialStep{}, false, true
		}
		if repochange.EpochCurrent(root.path, prior) {
			return credentialStep{}, false, false
		}
		if pub := repochange.PublicationAfter(root.path, prior); pub != nil {
			return root.makeStep(prior, false, nil, pub, cov, "publication_wait", reasonPublicationWait, prior.Value, 0, 0, 0, frozen.discarded), true, false
		}
		root.full, root.fullReq = true, credentialFullRequest{reason: reasonEpochMismatch, cause: "gap", stream: "shared"}
		return credentialStep{}, false, true

	case frozenGap:
		if isCredStream {
			if pub := repochange.CredentialPublicationAfter(root.path, prior); pub != nil {
				return root.makeCredentialStep(prior, nil, pub, cov, "gap", reasonEpochGap, prior.Value, 0, frozen.qSize, frozen.oldestMS, frozen.discarded), true, false
			}
			root.full, root.fullReq = true, credentialFullRequest{reason: reasonEpochGap, cause: "gap", stream: "credential"}
			return credentialStep{}, false, true
		}
		if pub := repochange.PublicationAfter(root.path, prior); pub != nil {
			return root.makeStep(prior, false, nil, pub, cov, "gap", reasonEpochGap, prior.Value, 0, frozen.qSize, frozen.oldestMS, frozen.discarded), true, false
		}
		root.full, root.fullReq = true, credentialFullRequest{reason: reasonEpochGap, cause: "gap", stream: "shared"}
		return credentialStep{}, false, true

	case frozenFull:
		trig := "shared"
		if isCredStream {
			trig = "credential"
		}
		root.full, root.fullReq = true, credentialFullRequest{reason: frozen.reason, cause: frozen.cause, stream: trig}
		return credentialStep{}, false, true

	case frozenEpochOnly:
		if isCredStream {
			return root.makeCredentialStep(frozen.epoch, nil, nil, cov, frozen.cause, frozen.reason, frozen.earliest, frozen.opening, frozen.qSize, frozen.oldestMS, frozen.discarded), true, false
		}
		return root.makeStep(frozen.epoch, false, nil, nil, cov, frozen.cause, frozen.reason, frozen.earliest, frozen.opening, frozen.qSize, frozen.oldestMS, frozen.discarded), true, false

	case frozenDelta:
		if isCredStream {
			return root.makeCredentialStep(frozen.epoch, frozen.paths, nil, cov, frozen.cause, frozen.reason, frozen.earliest, frozen.opening, frozen.qSize, frozen.oldestMS, frozen.discarded), true, false
		}
		return root.makeStep(frozen.epoch, false, frozen.paths, nil, cov, frozen.cause, frozen.reason, frozen.earliest, frozen.opening, frozen.qSize, frozen.oldestMS, frozen.discarded), true, false
	}
	return credentialStep{}, false, false
}

// settle records a step's outcome. It requires i.mu.
func (i *credentialIndex) settle(root *credentialRoot, step credentialStep, endCov repochange.CredentialWatchCoverage, err error) {
	root.applying = false
	if err != nil {
		i.settleErrorLocked(root, endCov, err)
		i.signal(root)
		return
	}
	if step.full {
		lossDuring := scanLossOccurred(step, endCov)
		unavailable := !endCov.Complete && !endCov.StableIncomplete
		if lossDuring || unavailable {
			root.invalidatedRepairs++
			root.ready = false
			if root.invalidatedRepairs >= maxInvalidatedRepairs {
				root.failedCoverage = endCov
				root.failure.kind = credentialFailureCoverage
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
		root.failure = credentialRootFailure{}
		root.failedCoverage = repochange.CredentialWatchCoverage{}
		root.err = nil
		root.epoch = step.epoch
		root.validatedEpoch = step.epoch
		root.credEpoch = step.credEpoch
		root.lossEpoch = endCov.LossEpoch
		root.incarnation = endCov.Incarnation
		root.validatedComplete = endCov.Complete
		root.validatedStableIncomplete = endCov.StableIncomplete
		root.ready, root.validated = true, i.now()
		root.passes++
		if root.passes == 1 {
			root.counts.baselinePasses++
		} else {
			root.counts.repairPasses++
		}
		drainIrrelevantPrefixLocked(root, false)
		drainIrrelevantPrefixLocked(root, true)
	} else {
		if step.isCredStream {
			root.credEpoch = step.credEpoch
		} else {
			root.epoch = step.epoch
		}
		if len(step.paths) > 0 {
			root.counts.scopeSteps++
		} else {
			root.counts.epochOnlySteps++
		}
		drainIrrelevantPrefixLocked(root, step.isCredStream)
	}
	i.signal(root)
}

func (i *credentialIndex) settleErrorLocked(root *credentialRoot, endCov repochange.CredentialWatchCoverage, err error) {
	root.ready = false
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// Preserve cancellation separately without consuming automatic repair budget.
		root.err = err
		return
	}
	if errors.Is(err, errCredentialStartupTimeout) {
		root.failedCoverage = endCov
		root.failure.kind = credentialFailureCoverage
		root.err = errCredentialCoverageUnavailable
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
		root.full = true
		root.fullReq = credentialFullRequest{reason: reasonFullRequested, cause: "transient_repair"}
		root.failure.pendingBackoff = i.transientRetryBackoff()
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

// changed queues or synchronously advances a shared-stream watcher event.
func (i *credentialIndex) changed(ctx context.Context, event repochange.Event) {
	i.handleChanged(ctx, event, false)
}

// credentialChanged queues or synchronously advances a credential-only event.
func (i *credentialIndex) credentialChanged(ctx context.Context, event repochange.Event) {
	i.handleChanged(ctx, event, true)
}

func (i *credentialIndex) handleChanged(ctx context.Context, event repochange.Event, isCredStream bool) {
	var syncRecords []credentialStepRecord
	i.mu.Lock()
	now := i.now()
	for _, root := range i.roots {
		// Idle failed or unready roots get a full pass at their next admission/recovery.
		if root.withdrawn || (!root.ready && !root.running) || (!root.running && root.err != nil) || !sameCredentialRootDir(root.path, event.ProjectDir) {
			continue
		}
		if rec, advanced := tryAdvanceIrrelevantLocked(root, event, isCredStream); advanced {
			i.signal(root)
			syncRecords = append(syncRecords, rec)
			continue
		}
		if isCredStream {
			root.credPending.enqueue(event, now)
		} else {
			root.pending.enqueue(event, now)
		}
		i.schedule(ctx, root)
	}
	i.mu.Unlock()
	for _, rec := range syncRecords {
		i.recordStep(rec)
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
			slog.WarnContext(ctx, "credential-file evidence retirement failed", "project_id", root.projectID, "root_id", root.id)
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
