package sourcesnapshot

import (
	"context"

	"github.com/lycaon/lycaon/internal/repochange"
)

// While delivery lags, compare through a direct survey and confirmation. An
// unwatched request cannot advance the watched head or its delta baseline. A
// stream that proves no order, or faulted, is not lagging: the confirmed content
// read that answers it is the same evidence every other capture there rests on.
func (req Request) forComparison(settle func(string) repochange.SettleStatus) Request {
	for _, root := range req.Roots {
		if req.Unwatched {
			break
		}
		switch settle(root.Path) {
		case repochange.SettleQuiet:
		case repochange.SettleUnproven, repochange.SettleInterrupted:
			req.unproven = true
		default:
			req.Unwatched = true
		}
	}
	return req
}

// initialRead selects one survey or incremental read before candidate construction.
func (req Request) initialRead(ctx context.Context, s *Store, root Root) (Request, deltaPlan, bool, bool) {
	rootReq := req
	if req.Unwatched {
		reason := SurveyIncompleteWatcher
		switch req.Verify {
		case VerifyContent:
			reason = SurveyExplicitVerifyContent
		case VerifyContentOnLag:
			rootReq.Verify = VerifyContent
		default:
		}
		return rootReq, deltaPlan{upTo: s.deltas.sequence(), reason: reason}, false, false
	}
	unsettled := false
	switch req.deliveryOf(ctx, s, root) {
	case repochange.SettleQuiet, repochange.SettleUnwatched:
	case repochange.SettleUnproven, repochange.SettleInterrupted:
		// The watcher cannot prove causal filesystem order: do not rely
		// on a timed quiet wait or incremental deltas. Verify admitted
		// content directly and require a confirming survey (including
		// for explicit VerifyContent requests), and never promote a
		// trusted delta baseline.
		rootReq.Verify = VerifyContent
		reason := SurveyIncompleteWatcher
		if req.Verify == VerifyContent {
			reason = SurveyExplicitVerifyContent
		}
		return rootReq, deltaPlan{upTo: s.deltas.sequence(), reason: reason}, false, true
	default:
		unsettled = true
	}
	if req.Verify == VerifyContent {
		return rootReq, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyExplicitVerifyContent}, unsettled, false
	}
	return rootReq, s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity()), unsettled, false
}

// deliveryOf settles root's watcher. A comparison settled every root already.
func (req Request) deliveryOf(ctx context.Context, s *Store, root Root) repochange.SettleStatus {
	switch {
	case req.unproven:
		return repochange.SettleUnproven
	case req.Verify == VerifyContentOnLag:
		return repochange.SettleQuiet
	}
	return s.settle(ctx, root.Path)
}

func (s *Store) settle(ctx context.Context, root string) repochange.SettleStatus {
	if s.settleRoot != nil {
		return s.settleRoot(ctx, root, QuietWait)
	}
	return repochange.SettleRootStatus(ctx, root, QuietWait)
}
