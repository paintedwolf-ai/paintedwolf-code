package sourcesnapshot

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
)

// Delta capture settles through the watcher barrier up to deltaQuietWait,
// falling back to a deltaQuietGrace timed wait when a root's barrier cannot be proven.
const (
	deltaQuietGrace = 150 * time.Millisecond
	deltaQuietWait  = 750 * time.Millisecond
)

// Without a proven barrier, compare through a direct survey and confirmation.
// An unwatched request cannot advance the watched head or its delta baseline.
func (req Request) forComparison(settle func(string) repochange.SettleStatus) Request {
	for _, root := range req.Roots {
		if req.Unwatched || settle(root.Path) != repochange.SettleQuiet {
			req.Unwatched = true
			break
		}
	}
	return req
}

// initialRead selects one survey or incremental read before candidate construction.
func (req Request) initialRead(ctx context.Context, s *Store, root Root) (Request, deltaPlan, bool, bool) {
	if req.Unwatched {
		reason := SurveyIncompleteWatcher
		switch req.Verify {
		case VerifyContent:
			reason = SurveyExplicitVerifyContent
		case VerifyContentOnLag:
			req.Verify = VerifyContent
		case VerifyStat:
		}
		return req, deltaPlan{upTo: s.deltas.sequence(), reason: reason}, false, false
	}
	// Comparison requests already established delivery for every root.
	unsettled := false
	confirmRequired := false
	if req.Verify != VerifyContentOnLag {
		settle := s.settleRoot
		if settle == nil {
			settle = repochange.SettleRootStatus
		}
		switch settle(ctx, root.Path, QuietWait) {
		case repochange.SettleQuiet, repochange.SettleUnwatched:
		case repochange.SettleUnproven:
			// The watcher cannot prove causal filesystem order: do not rely
			// on a timed quiet wait or incremental deltas. Verify admitted
			// content directly and require a confirming survey (including
			// for explicit VerifyContent requests), and never promote a
			// trusted delta baseline.
			rootReq := req
			rootReq.Verify = VerifyContent
			reason := SurveyIncompleteWatcher
			if req.Verify == VerifyContent {
				reason = SurveyExplicitVerifyContent
			}
			return rootReq, deltaPlan{upTo: s.deltas.sequence(), reason: reason}, false, true
		default:
			unsettled = true
		}
	}
	if req.Verify == VerifyContent {
		return req, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyExplicitVerifyContent}, unsettled, confirmRequired
	}
	return req, s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity()), unsettled, confirmRequired
}
