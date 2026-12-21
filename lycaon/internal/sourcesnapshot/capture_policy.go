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
func (req Request) initialRead(ctx context.Context, s *Store, root Root) (Request, deltaPlan, bool) {
	if req.Verify == VerifyContent {
		return req, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyExplicitVerifyContent}, false
	}
	if req.Unwatched {
		if req.Verify == VerifyContentOnLag {
			req.Verify = VerifyContent
		}
		return req, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyIncompleteWatcher}, false
	}
	// Comparison requests already established delivery for every root.
	unsettled := false
	if req.Verify != VerifyContentOnLag {
		switch repochange.SettleRootStatus(ctx, root.Path, deltaQuietWait) {
		case repochange.SettleQuiet, repochange.SettleUnwatched:
		case repochange.SettleUnproven:
			if req.Settle {
				req.Verify = VerifyContent
				return req, deltaPlan{upTo: s.deltas.sequence(), reason: SurveyIncompleteWatcher}, false
			}
			unsettled = !repochange.WaitQuiet(ctx, root.Path, deltaQuietGrace, deltaQuietWait)
		default:
			unsettled = true
		}
	}
	return req, s.deltas.begin(root.Path, s.scopeFor(ctx, req, root).Identity()), unsettled
}
