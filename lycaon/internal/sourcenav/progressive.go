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

type stageReach func(navcapture.ReachRequest, ReachListInput) string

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
	s.mu.Lock()
	if view.Path == "" || s.sessionGen[in.SessionID] != generation || !foregroundActive(ctx) || !d.current(s.captures) {
		s.mu.Unlock()
		go d.withdraw()
		return nil
	}
	d.ctx, d.cancel = context.WithTimeout(context.Background(), preparationLifetime)
	s.activePreps[d] = struct{}{}
	context.AfterFunc(d.ctx, func() { s.settleReach(d, false) })
	s.mu.Unlock()
	return d
}

func (d *reachDelivery) current(index *navcapture.CaptureIndex) bool {
	return index.ScopeInvalidationGen(d.request.Manifest.ScopeID) == d.list.Result.ScopeGeneration
}

// Settle is the admission boundary. A dropped or superseded optional note
// never starts a build, even when its first generation was already staged.
func (s *Service) settleReach(d *reachDelivery, delivered bool) {
	s.mu.Lock()
	if _, active := s.activePreps[d]; !active || d.settled {
		s.mu.Unlock()
		return
	}
	d.settled = true
	delivered = delivered && d.ctx.Err() == nil
	cov := d.list.Result.Coverage
	follow := delivered && d.view.Advance != nil && !cov.Complete && !cov.NonCallableGrammar && (len(d.request.Manifest.Files) > 0 || d.request.Manifest.AwaitFirst != nil)
	if follow {
		n, local := 0, 0
		for other := range s.activePreps {
			if other.settled {
				n++
				if other.sessionID == d.sessionID {
					local++
				}
			}
		}
		follow = n <= maxSubscriptions && local <= maxSessionSubscriptions
	}
	if !follow {
		delete(s.activePreps, d)
		d.cancel()
	}
	s.mu.Unlock()
	if !delivered || !d.current(s.captures) {
		go d.withdraw()
		if follow {
			s.finishReach(d)
		}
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
	if d.ctx.Err() != nil {
		return
	}
	if await := d.request.Manifest.AwaitFirst; await != nil {
		ready, ok := await(d.ctx)
		if !ok {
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
	d.request.MaxParseFiles = 0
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
		if result.Coverage.AnalyzedFiles >= prior.Coverage.AnalyzedFiles && result.DistinctSites >= prior.DistinctSites {
			d.list.Result = result
			if !d.view.Advance(d.ctx, FormatReachList(d.list)) {
				return
			}
		}
		if result.Finished {
			return
		}
	}
}
