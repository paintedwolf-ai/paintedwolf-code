package sourcesnapshot

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
)

// deltaQuietWait bounds the watcher settle barrier before a watched capture.
const deltaQuietWait = 750 * time.Millisecond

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
	// Comparison requests already established delivery for every root.
	if req.Verify == VerifyContentOnLag {
		return rootReq, s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity()), false, false
	}
	settle := s.settleRoot
	if settle == nil {
		settle = repochange.SettleRootStatus
	}
	switch settle(ctx, root.Path, deltaQuietWait) {
	case repochange.SettleQuiet, repochange.SettleUnwatched:
		if req.Verify == VerifyContent {
			return rootReq, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyExplicitVerifyContent}, false, false
		}
		return rootReq, s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity()), false, false
	case repochange.SettleUnproven, repochange.SettleInterrupted:
		// The watcher cannot prove causal filesystem order: do not rely on a
		// timed quiet wait or incremental deltas. Verify admitted content
		// directly and require a confirming survey (including for explicit
		// VerifyContent requests), and never promote a trusted delta baseline.
		rootReq.Verify = VerifyContent
		reason := SurveyIncompleteWatcher
		if req.Verify == VerifyContent {
			reason = SurveyExplicitVerifyContent
		}
		return rootReq, deltaPlan{upTo: s.deltas.sequence(), reason: reason}, false, true
	default:
		if req.Verify == VerifyContent {
			return rootReq, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyExplicitVerifyContent}, true, false
		}
		return rootReq, s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity()), true, false
	}
}
