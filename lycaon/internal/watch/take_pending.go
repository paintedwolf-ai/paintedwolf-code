package watch

import (
	"context"
	"database/sql"
	"errors"
)

// takenMatches is what one delivery takes from the watches it looks at.
type takenMatches struct {
	matches  []RecordedMatch
	overflow *OverflowSummary
	watches  []takenWatch
	// heldBack names each watch with a match that could not be checked.
	heldBack map[string]bool
	// retired says that a match its reader already knows was settled.
	retired bool
	bytes   int
}

type takenWatch struct {
	reg Registration
	may func(kind string) authorityAnswer
}

// takePendingTx gathers the pending matches one delivery may carry, within the
// size of a batch. What cannot be checked now stays pending and holds back
// nothing else. A reader is told of a withheld match without its evidence; a
// wake leaves it pending, and starts only from a watch that wakes.
func takePendingTx(ctx context.Context, s *Store, tx *sql.Tx, owner Owner, regs []Registration, wake bool, nowStr string) (takenMatches, error) {
	taken := takenMatches{heldBack: map[string]bool{}}
	for i := range regs {
		reg := &regs[i]
		if wake && len(taken.matches) == 0 && reg.Lifecycle.Delivery != DeliveryWake {
			break
		}
		if taken.overflow != nil && reg.Lifecycle.Overflow != nil {
			continue
		}
		if err := taken.fromWatchTx(ctx, s, tx, owner, reg, wake, nowStr); err != nil {
			return takenMatches{}, err
		}
	}
	return taken, nil
}

func (t *takenMatches) fromWatchTx(ctx context.Context, s *Store, tx *sql.Tx, owner Owner, reg *Registration, wake bool, nowStr string) error {
	pending, err := loadPendingMatchesTx(ctx, tx, reg.WatchID)
	if err != nil {
		return err
	}
	may := matchAuthority(ctx, s, *reg)
	before := len(t.matches)
	for _, m := range pending {
		if wake && m.Restricted {
			continue
		}
		answer := may(m.SourceKind)
		if errors.Is(answer.err, ErrSourceUnchecked) {
			t.heldBack[reg.WatchID] = true
			continue
		}
		if answer.err != nil {
			return answer.err
		}
		if wake && !answer.allowed {
			continue
		}
		hasClaim, alreadyAdmitted, existingReceipt, err := presentationClaimStateTx(ctx, tx, owner, m.OccurrenceID)
		if err != nil {
			return err
		}
		if alreadyAdmitted {
			if err := retireAdmittedPendingMatchTx(ctx, tx, reg, m.MatchID, existingReceipt, nowStr); err != nil {
				return err
			}
			t.retired = true
			continue
		}
		m.Handle = reg.Handle
		m.SharedPresentation = hasClaim
		if !answer.allowed || m.Restricted {
			m = redactRecordedMatch(m, reg.WatchID, answer.reason)
		}
		entryBytes := len(m.Evidence) + 64
		if len(t.matches) > 0 && t.bytes+entryBytes > MaxBatchBytes {
			break
		}
		t.matches = append(t.matches, m)
		t.bytes += entryBytes
	}
	if len(t.matches) == before {
		return nil
	}
	t.watches = append(t.watches, takenWatch{reg: *reg, may: may})
	if reg.Lifecycle.Overflow == nil {
		return nil
	}
	allowed, _, err := everyCondition(*reg, may)
	if err == nil && allowed {
		t.overflow = reg.Lifecycle.Overflow
	}
	return err
}

func (t *takenMatches) matchIDs() []string {
	ids := make([]string, 0, len(t.matches))
	for _, m := range t.matches {
		ids = append(ids, m.MatchID)
	}
	return ids
}

func (t *takenMatches) watchIDs() []string {
	ids := make([]string, 0, len(t.watches))
	for _, w := range t.watches {
		ids = append(ids, w.reg.WatchID)
	}
	return ids
}
