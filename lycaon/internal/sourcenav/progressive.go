package sourcenav

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

const (
	maxSubscriptions        = 32
	maxSessionSubscriptions = 8
	publicationInterval     = 100 * time.Millisecond
)

type summaryAuthority interface {
	AllowReachSummary(context.Context, navcapture.CaptureManifest) bool
}

func currentSummary(ctx context.Context, provider ManifestProvider, index *navcapture.CaptureIndex, manifest navcapture.CaptureManifest, result navcapture.ReachResult) bool {
	if result.Coverage.PartialReason == "scope_invalidated" || ctx.Err() != nil {
		return false
	}
	if checker, ok := provider.(summaryAuthority); ok && !checker.AllowReachSummary(ctx, manifest) {
		return false
	}
	return ctx.Err() == nil && index.ScopeInvalidationGen(manifest.ScopeID) == result.ScopeGeneration
}

func (v PublishedReach) canProgress(manifest navcapture.CaptureManifest, result navcapture.ReachResult) bool {
	return v.Path != "" && v.Advance != nil && !result.Coverage.Complete && !result.Coverage.NonCallableGrammar && ((result.Coverage.PendingFiles > 0 && len(manifest.Files) > 0) || manifest.AwaitFirst != nil)
}

// publishReach stages a list and returns its view, empty when none can be shown.
type publishReach func(navcapture.ReachRequest, ReachListInput) PublishedReach

type reachDelivery struct {
	sessionID string
	request   navcapture.ReachRequest
	list      ReachListInput
	view      PublishedReach
	ctx       context.Context
	cancel    context.CancelFunc
	settled   bool
	once      sync.Once
}

func (d *reachDelivery) withdraw() {
	d.once.Do(func() {
		if d.view.Withdraw != nil {
			d.view.Withdraw()
		}
	})
}

// stageReach publishes the first generation of a list and reserves its place
// among the followed lists. It returns nil when the list cannot be shown.
func (s *Service) stageReach(ctx context.Context, in EvaluateInput, generation uint64, req navcapture.ReachRequest, list ReachListInput) *reachDelivery {
	if s.publisher == nil || ctx.Err() != nil || list.Result.Coverage.PartialReason == "scope_invalidated" {
		return nil
	}
	view := s.publisher.PublishReach(ctx, ReachPublishRequest{
		SessionID: in.SessionID, ProjectID: in.ProjectID, SessionOutputDir: in.SessionOutputDir,
		Policy: list.Policy, ScopeID: req.Manifest.ScopeID, ViewID: req.Manifest.ViewID, RootID: req.Manifest.RootID, RootPath: req.Manifest.RootPath, PathRules: req.Manifest.PathRules,
		Generation: list.Result.Generation, Body: FormatReachList(list),
	})
	d := &reachDelivery{sessionID: in.SessionID, request: req, list: list, view: view}
	s.mu.Lock()
	if view.Path == "" || sanitizeDisplay(view.Path) != view.Path || s.sessionGen[in.SessionID] != generation || ctx.Err() != nil || !d.current(s.captures) || (d.indexing() && !s.subscriptionAvailableLocked(d.sessionID)) {
		s.mu.Unlock()
		go d.withdraw()
		return nil
	}
	// A list outlives the call that staged it. It ends when its files are read,
	// when its note is not delivered, or with its session.
	d.ctx, d.cancel = context.WithCancel(context.Background())
	s.activePreps[d] = struct{}{}
	s.mu.Unlock()
	return d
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
	cov := d.list.Result.Coverage
	delivered = delivered && d.current(s.captures)
	needsProgress := delivered && d.view.Advance != nil && !cov.Complete && !cov.NonCallableGrammar && (len(d.request.Manifest.Files) > 0 || d.request.Manifest.AwaitFirst != nil)
	follow := needsProgress && (d.indexing() || s.subscriptionAvailableLocked(d.sessionID))
	d.settled = true
	if !needsProgress {
		delete(s.activePreps, d)
		d.cancel()
	}
	s.mu.Unlock()
	switch {
	case !delivered:
		go d.withdraw()
	case follow:
		go s.followReach(d)
	case needsProgress:
		go func() {
			defer s.finishReach(d)
			d.closePartial("admission_limit")
		}()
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
	if await := d.request.Manifest.AwaitFirst; await != nil {
		ready, ok := await(d.ctx)
		if !ok {
			if d.current(s.captures) {
				d.closePartial("manifest_changed")
			} else {
				d.withdraw()
			}
			return
		}
		d.request.Manifest = ready
	}
	if !d.current(s.captures) {
		d.withdraw()
		return
	}
	d.request.MaxParseFiles = 0
	d.request.MaxForegroundBytes = 0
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
		extends := extendsSelection(d.list.Result, result)
		if extends {
			d.list.Result = result
			if !d.advance() {
				return
			}
		}
		if result.Finished {
			if !extends {
				reason := result.Coverage.PartialReason
				if reason == "" || reason == "indexing" {
					reason = "capture_gap"
				}
				d.closePartial(reason)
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

// closePartial writes the last generation of a list that will not be completed.
func (d *reachDelivery) closePartial(reason string) {
	d.list.Result.Coverage.PartialReason = reason
	d.advance()
}

// advance replaces the list's content. A list that can no longer be written
// would claim to be indexing for ever, so it is withdrawn.
func (d *reachDelivery) advance() bool {
	if d.view.Advance(d.ctx, FormatReachList(d.list)) {
		return true
	}
	if d.ctx.Err() == nil {
		slog.WarnContext(d.ctx, "withdraw source navigation list that cannot be updated", "session_id", d.sessionID, "path", d.view.Path)
	}
	d.withdraw()
	return false
}
