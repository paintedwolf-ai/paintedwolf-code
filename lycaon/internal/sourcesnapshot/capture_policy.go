package sourcesnapshot

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
)

const deltaQuietWait = 750 * time.Millisecond

// While delivery lags, compare through a direct survey and confirmation. An
// unwatched request cannot advance the watched head or its delta baseline. A
// platform that never proves order is not lagging: its confirmed content read
// is the same evidence that every other capture there rests on.
func (req Request) forComparison(settle func(string) repochange.SettleStatus) Request {
	for _, root := range req.Roots {
		if req.Unwatched {
			break
		}
		switch settle(root.Path) {
		case repochange.SettleQuiet:
		case repochange.SettleUnproven:
			req.unproven = true
		case repochange.SettleUnsettled, repochange.SettleUnwatched:
			req.Unwatched = true
		}
	}
	return req
}

// asRead names the read that req leads to, so that requests for the same read
// share it. Where delivery is unproven every read checks content.
func (req Request) asRead(watcher *sourceWatcher) Request {
	req.Verify = req.Verify.Normalized()
	if req.Unwatched || req.Verify != VerifyStat {
		return req
	}
	for _, root := range req.Roots {
		if !watcher.unproven(root.Path) {
			return req
		}
	}
	req.Verify = VerifyContent
	return req
}

// initialRead selects one survey or incremental read before candidate construction.
func (req Request) initialRead(ctx context.Context, s *Store, root Root) (Request, deltaPlan, bool, bool) {
	if req.Unwatched {
		reason := SurveyUnwatched
		switch req.Verify {
		case VerifyContent, VerifyReread:
			reason = SurveyExplicitVerifyContent
		case VerifyContentOnLag:
			req.Verify = VerifyContent
		case VerifyStat:
		}
		return req, deltaPlan{upTo: s.deltas.sequence(), reason: reason}, false, false
	}
	unsettled := false
	switch req.deliveryOf(ctx, s, root) {
	case repochange.SettleQuiet, repochange.SettleUnwatched:
	case repochange.SettleUnproven:
		// The watcher cannot prove causal filesystem order: do not rely
		// on a timed quiet wait or incremental deltas. Verify admitted
		// content directly, require the survey to prove itself or a
		// second one (including for requests that name a content mode),
		// and never promote a trusted delta baseline.
		rootReq := req
		if !req.Verify.checksContent() {
			rootReq.Verify = VerifyContent
		}
		return rootReq, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyDeliveryUnproven}, false, true
	default:
		unsettled = true
	}
	if req.Verify.checksContent() {
		return req, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyExplicitVerifyContent}, unsettled, false
	}
	return req, s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity()), unsettled, false
}

// deliveryOf settles root's watcher. A comparison settled every root already.
func (req Request) deliveryOf(ctx context.Context, s *Store, root Root) repochange.SettleStatus {
	switch {
	case req.unproven:
		return repochange.SettleUnproven
	case req.Verify == VerifyContentOnLag:
		return repochange.SettleQuiet
	}
	return s.watcher.settle(ctx, root.Path, QuietWait)
}

// sourceWatcher is what captures ask of the file watcher.
type sourceWatcher struct {
	ensure   func(ctx context.Context, root string)
	settle   func(ctx context.Context, root string, maxWait time.Duration) repochange.SettleStatus
	complete func(root string) bool
	// unproven reports a watched root whose events the platform may lose.
	unproven func(root string) bool
}

func processWatcher() *sourceWatcher {
	return &sourceWatcher{
		ensure:   repochange.EnsureRoot,
		settle:   repochange.SettleRootStatus,
		complete: func(root string) bool { return repochange.Coverage(root).Complete },
		unproven: func(root string) bool {
			coverage := repochange.Coverage(root)
			return coverage.Complete && !coverage.Proven
		},
	}
}
