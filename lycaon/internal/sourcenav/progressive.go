package sourcenav

import (
	"context"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

// Bound pending disk publications separately from admitted subscriptions.
// A stalled filesystem must not keep optional delivery on the tool's path.
var publicationSlots = make(chan struct{}, 16)

const (
	maxSubscriptions        = 32
	maxSessionSubscriptions = 8
	preparationLifetime     = 2 * time.Minute
	publicationInterval     = 100 * time.Millisecond
)

// A reach view can require two durable file publications. Leave part of
// the original foreground budget for rendering and a fresh grant check when
// the snapshot already contains verified matches that can stand alone.
const inlineReachReserve = 6 * time.Millisecond

type summaryAuthority interface {
	AllowReachSummary(context.Context, navcapture.CaptureManifest) bool
}

func currentSummary(ctx context.Context, provider ManifestProvider, index *navcapture.CaptureIndex, manifest navcapture.CaptureManifest, result navcapture.ReachResult) bool {
	if result.Coverage.PartialReason == "scope_invalidated" || !foregroundActive(ctx) {
		return false
	}
	if manifest.BindingCurrent != nil && !manifest.BindingCurrent() {
		return false
	}
	if manifest.Authorize != nil && !manifest.Authorize(ctx) {
		return false
	}
	if checker, ok := provider.(summaryAuthority); ok && !checker.AllowReachSummary(ctx, manifest) {
		return false
	}
	return foregroundActive(ctx) && index.ScopeInvalidationGen(manifest.ScopeID) == result.ScopeGeneration
}

func (v PublishedReach) canProgress(manifest navcapture.CaptureManifest, result navcapture.ReachResult) bool {
	// Alias recovery can have complete spelling coverage and still need a
	// binding pass. A terminal partial with no pending work cannot progress.
	waiting := result.Coverage.PendingFiles > 0 || result.Coverage.PartialReason == "bindings_pending"
	return v.Path != "" && v.Advance != nil && !result.Coverage.Complete && !result.Coverage.NonCallableGrammar && ((waiting && len(manifest.Files) > 0) || manifest.AwaitFirst != nil)
}

type stageReach func(navcapture.ReachRequest, ReachListInput) PublishedReach

type reachDelivery struct {
	sessionID string
	request   navcapture.ReachRequest
	list      ReachListInput
	view      PublishedReach
	ctx       context.Context
	cancel    context.CancelFunc
	settled   bool
	once      sync.Once
	release   func()
}

func (d *reachDelivery) withdraw() {
	d.once.Do(func() {
		defer d.release()
		if d.view.Withdraw != nil {
			d.view.Withdraw()
		}
	})
}

func foregroundActive(ctx context.Context) bool {
	deadline, limited := ctx.Deadline()
	return ctx.Err() == nil && (!limited || time.Now().Before(deadline))
}

func (s *Service) stageReach(ctx context.Context, in EvaluateInput, generation uint64, req navcapture.ReachRequest, list ReachListInput) *reachDelivery {
	if s.publisher == nil || !foregroundActive(ctx) || list.Result.Coverage.PartialReason == "scope_invalidated" {
		return nil
	}
	if len(list.bindings) > 0 && !list.mayDeliver(ctx, req.Manifest) {
		return nil
	}
	if deadline, limited := ctx.Deadline(); limited && list.Result.DistinctSites > 0 {
		if _, canCheck := s.manifests.(summaryAuthority); canCheck {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline.Add(-inlineReachReserve))
			defer cancel()
			if !foregroundActive(ctx) {
				return nil
			}
		}
	}
	publication := ReachPublishRequest{
		SessionID: in.SessionID, ProjectID: in.ProjectID, SessionOutputDir: in.SessionOutputDir,
		Policy: list.Policy, ScopeID: req.Manifest.ScopeID, ViewID: req.Manifest.ViewID, RootID: req.Manifest.RootID, RootPath: req.Manifest.RootPath,
		Generation: list.Result.Generation, Body: FormatReachList(list),
	}
	select {
	case publicationSlots <- struct{}{}:
	default:
		return nil
	}
	ready := make(chan PublishedReach)
	go func() {
		view := s.publisher.PublishReach(ctx, publication)
		select {
		case ready <- view:
		case <-ctx.Done():
			defer func() { <-publicationSlots }()
			if view.Withdraw != nil {
				view.Withdraw()
			}
		}
	}()
	var view PublishedReach
	select {
	case <-ctx.Done():
		return nil
	case view = <-ready:
	}
	d := &reachDelivery{sessionID: in.SessionID, request: req, list: list, view: view, release: sync.OnceFunc(func() { <-publicationSlots })}
	if len(list.bindings) > 0 && !list.mayDeliver(ctx, req.Manifest) {
		go d.withdraw()
		return nil
	}
	s.mu.Lock()
	if view.Path == "" || sanitizeDisplay(view.Path) != view.Path || s.sessionGen[in.SessionID] != generation || !foregroundActive(ctx) || !d.current(s.captures) || (d.indexing() && !s.subscriptionAvailableLocked(d.sessionID)) {
		s.mu.Unlock()
		go d.withdraw()
		return nil
	}
	s.registerPreparationLocked(d)
	s.mu.Unlock()
	return d
}

// registerPreparationLocked starts the subscriber's independent lifetime.
// The caller still holds the generation fence. The foreground context ends
// when Prepare returns and must not cancel a delivered subscriber.
func (s *Service) registerPreparationLocked(d *reachDelivery) {
	d.ctx, d.cancel = context.WithTimeout(context.Background(), preparationLifetime)
	s.activePreps[d] = struct{}{}
	context.AfterFunc(d.ctx, func() { s.settleReach(d, false) })
}

func (d *reachDelivery) current(index *navcapture.CaptureIndex) bool {
	return index.ScopeInvalidationGen(d.request.Manifest.ScopeID) == d.list.Result.ScopeGeneration
}

// A staged zero can only describe indexing when it has reserved capacity.
// activePreps already tracks every staged view until withdrawal or settlement.
func (d *reachDelivery) indexing() bool {
	return d.list.Result.DistinctSites == 0 && d.view.canProgress(d.request.Manifest, d.list.Result)
}

func (s *Service) subscriptionAvailableLocked(sessionID string) bool {
	n, local := 0, 0
	for other := range s.activePreps {
		// A settled subscriber may be advancing its list off-lock.
		if other.settled || other.indexing() {
			n++
			if other.sessionID == sessionID {
				local++
			}
		}
	}
	return n < maxSubscriptions && local < maxSessionSubscriptions
}

// Settle is the admission boundary. A dropped or superseded optional note
// never starts a build, even when its first generation was already staged.
func (s *Service) settleReach(d *reachDelivery, delivered bool) {
	s.mu.Lock()
	if _, active := s.activePreps[d]; !active || d.settled {
		s.mu.Unlock()
		return
	}
	delivered = delivered && d.ctx.Err() == nil
	cov := d.list.Result.Coverage
	needsProgress := delivered && d.view.Advance != nil && !cov.Complete && !cov.NonCallableGrammar && (len(d.request.Manifest.Files) > 0 || d.request.Manifest.AwaitFirst != nil)
	follow := needsProgress && (d.indexing() || s.subscriptionAvailableLocked(d.sessionID))
	d.settled = true
	if !needsProgress {
		delete(s.activePreps, d)
		d.cancel()
	}
	s.mu.Unlock()
	if !delivered || !d.current(s.captures) {
		go d.withdraw()
		if needsProgress {
			s.finishReach(d)
		}
		return
	}
	if needsProgress && !follow {
		go func() {
			defer d.release()
			defer s.finishReach(d)
			if d.ctx.Err() == nil {
				d.closePartial(d.ctx, "admission_limit")
			}
		}()
		return
	}
	d.release()
	if follow {
		go s.followReach(d)
	}
}

func (s *Service) finishReach(d *reachDelivery) {
	s.mu.Lock()
	delete(s.activePreps, d)
	s.mu.Unlock()
	d.cancel()
}

func (s *Service) followReach(d *reachDelivery) {
	defer s.finishReach(d)
	defer func() {
		if d.ctx.Err() == context.DeadlineExceeded && !d.list.Result.Coverage.Complete {
			d.closePartial(d.ctx, "budget_exhausted")
		}
	}()
	if d.ctx.Err() != nil {
		return
	}
	if await := d.request.Manifest.AwaitFirst; await != nil {
		ready, ok := await(d.ctx)
		if !ok {
			if !d.current(s.captures) {
				d.withdraw()
				return
			}
			if d.ctx.Err() == nil {
				d.list.Result.Coverage.PartialReason = "manifest_changed"
				d.view.Advance(d.ctx, FormatReachList(d.list))
			}
			return
		}
		d.request.Manifest = ready
	}
	if !d.current(s.captures) {
		d.withdraw()
		return
	}
	if d.request.BindCalls && d.replayPrepared(s.captures) {
		return
	}
	d.request.MaxParseFiles = 0
	d.request.ColdParseReserve = 0
	prep := s.captures.StartPreparation(d.ctx, d.request)
	defer prep.Unsubscribe()
	var generation uint64
	for {
		// Coalesce fast parses without hiding the last partial generation when
		// the next file blocks. A finished build bypasses the throttle.
		select {
		case <-d.ctx.Done():
			return
		case <-prep.Done():
		case <-time.After(publicationInterval):
		}
		result, ok := prep.WaitGeneration(d.ctx, generation)
		if !ok || d.ctx.Err() != nil {
			return
		}
		generation = result.Generation
		if !d.current(s.captures) || result.Coverage.PartialReason == "scope_invalidated" {
			d.withdraw()
			return
		}
		// A late subscriber may still be catching up to its foreground evidence.
		prior := d.list.Result
		extends := extendsSelection(prior, result)
		if extends {
			d.list.Result = result
			if result.Finished && d.request.BindCalls {
				d.list.bindCalls(d.ctx, s.captures.PreparedCalls(d.ctx, d.request))
			}
			if !d.list.mayDeliver(d.ctx, d.request.Manifest) {
				d.withdraw()
				return
			}
			if !d.view.Advance(d.ctx, FormatReachList(d.list)) {
				return
			}
		}
		if result.Finished {
			if len(d.list.bindings) > 0 && !d.list.mayDeliver(d.ctx, d.request.Manifest) {
				d.withdraw()
				return
			}
			if !extends {
				reason := result.Coverage.PartialReason
				if reason == "" || reason == "indexing" {
					reason = "capture_gap"
				}
				d.closePartial(d.ctx, reason)
			}
			return
		}
	}
}

// Retain already-delivered evidence when a cold subscriber encounters a
// stale pin or quota gap replaying a foreground cache hit. Both selections
// use the same stable row ordering, so a single pass proves containment.
func extendsSelection(previous, next navcapture.ReachResult) bool {
	if previous.Coverage.AnalyzedFiles > next.Coverage.AnalyzedFiles || len(previous.Rows) > len(next.Rows) {
		return false
	}
	i := 0
	for _, row := range next.Rows {
		if i == len(previous.Rows) {
			break
		}
		if row == previous.Rows[i] {
			i++
		}
	}
	return i == len(previous.Rows)
}

func (d *reachDelivery) closePartial(ctx context.Context, reason string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	d.list.bindings = nil
	d.list.Result.Coverage.PartialReason = reason
	d.view.Advance(ctx, FormatReachList(d.list))
}

// Settlement can lag behind completion of another occurrence. Reuse its
// detached graph only while both the captures and the grant remain current.
func (d *reachDelivery) replayPrepared(index *navcapture.CaptureIndex) bool {
	result, p := index.ReplayPrepared(d.ctx, d.request)
	if !d.current(index) || !d.list.mayDeliver(d.ctx, d.request.Manifest) {
		d.withdraw()
		return true
	}
	if p == nil || !extendsSelection(d.list.Result, result) {
		return false
	}
	list := d.list
	list.Result = result
	list.bindCalls(d.ctx, p)
	if !list.mayDeliver(d.ctx, d.request.Manifest) {
		d.withdraw()
		return true
	}
	d.list = list
	d.view.Advance(d.ctx, FormatReachList(list))
	if !d.current(index) || !list.mayDeliver(d.ctx, d.request.Manifest) {
		d.withdraw()
	}
	return true
}
