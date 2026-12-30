package queryengine

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// fireBuilder turns what an evaluation read into the fires that a subscription
// owes for it. It changes only the subscription that it is given.
type fireBuilder struct {
	bootID  string
	clock   watch.Clock
	catalog sqlshape.CatalogView
}

// settle moves sub to the answer that snap holds and returns the fires it owes
// for it. viewChanged says that its reader sees something else than before.
func (b fireBuilder) settle(sub *Subscription, snap EvalSnapshot, key []byte, unread int64, viewChanged bool) []DeliveryEnvelope {
	registered, hadBaseline, wasComplete := sub.Position, sub.hasBaseline(), sub.Complete
	sub.Position, sub.Complete, sub.undecided = snap.Position.Clone(), snap.Complete, nil

	var fires []DeliveryEnvelope
	if viewChanged {
		fires = append(fires, b.fire(sub, snap, DeliveryBasisChanged, nil, nil, nil))
	}
	switch sub.Analysis.Mode {
	case sqlshape.ModeSatisfied:
		if !snap.decides() {
			sub.leaveUndecided(snap)
			break
		}
		sub.State = StateArmed
		// The answer under the new view says more than that the view changed.
		if env := b.satisfied(sub, snap); env != nil {
			fires = []DeliveryEnvelope{*env}
		}
	case sqlshape.ModeChange:
		if !snap.Complete {
			// Only whole answers can be compared.
			sub.leaveUndecided(snap)
			switch {
			case viewChanged:
				sub.State, sub.Baseline = StateWaitingForCompleteness, Baseline{Rows: RowMultiset{}, Keyed: KeyedMap{}}
			case !hadBaseline:
				sub.Position = registered
			}
			break
		}
		sub.State = StateArmed
		if hadBaseline && !viewChanged {
			if env := b.changed(sub, snap, key); env != nil {
				fires = append(fires, *env)
				if !sub.Repeat {
					sub.end(TerminalCompleted)
				}
			}
			break
		}
		sub.takeBaseline(key, snap)
		if !viewChanged && snap.Position.MovedSince(registered) {
			fires = append(fires, b.fire(sub, snap, DeliveryFirstAnswer, nil, nil, nil))
		}
		for i := range fires {
			fires[i].ChangesToldFrom = &snap.WallClock
		}
	case sqlshape.ModeOccurrence:
		sub.State = StateArmed
		if !snap.Complete {
			sub.leaveUndecided(snap)
		}
		fires = append(fires, b.occurrences(sub, snap, unread)...)
		if snap.HasMorePages && sub.State != StateTerminal {
			sub.Pending.Eval = true
		}
	}
	if wasComplete && sub.undecided != nil && len(fires) == 0 {
		fires = append(fires, b.fire(sub, snap, DeliveryIncomplete, nil, nil, nil))
	}
	return fires
}

// satisfied reports the condition when it starts to hold.
func (b fireBuilder) satisfied(sub *Subscription, snap EvalSnapshot) *DeliveryEnvelope {
	if len(snap.Rows) == 0 {
		sub.Armed = sub.Armed || sub.Repeat
		return nil
	}
	if !sub.Armed {
		return nil
	}
	sub.Armed = false
	env := b.fire(sub, snap, DeliverySatisfied, snap.Rows, nil, nil)
	if !sub.Repeat {
		sub.end(TerminalCompleted)
	} else if sub.Analysis.HasClockInput {
		sub.AnchorTime = snap.WallClock
		sub.Pending.Eval = true
	}
	return &env
}

func (b fireBuilder) changed(sub *Subscription, snap EvalSnapshot, key []byte) *DeliveryEnvelope {
	want := map[sqlshape.Transition]bool{}
	for _, t := range sub.Analysis.Transitions {
		want[t] = true
	}

	var desc ChangeDescription
	var deliveredRows []Row

	if len(sub.Analysis.KeyColumns) > 0 {
		indices := resolveKeyIndices(snap.Columns, sub.Analysis.KeyColumns)
		curr, currRows := BuildKeyedMap(key, snap.Rows, indices, sub.Analysis.KeyDisclosure)
		desc, deliveredRows = DiffKeyed(sub.Baseline.Keyed, curr, currRows, sub.Analysis.KeyDisclosure, sub.Analysis.KeyStability, sub.Analysis.Transitions)
		sub.Baseline.Keyed = curr
	} else {
		curr := BuildRowMultiset(key, snap.Rows)
		desc = DiffMultiset(sub.Baseline.Rows, curr)
		if want[sqlshape.TransitionAdded] || want[sqlshape.TransitionBecameNonEmpty] {
			deliveredRows = addedRows(key, sub.Baseline.Rows, snap.Rows)
		}
		sub.Baseline.Rows = curr
		sub.Baseline.Digest = ResultDigest(snap.Columns, curr)
	}

	fired := (want[sqlshape.TransitionAdded] && desc.Added > 0) ||
		(want[sqlshape.TransitionRemoved] && desc.Removed > 0) ||
		(want[sqlshape.TransitionUpdated] && desc.Updated > 0) ||
		(want[sqlshape.TransitionBecameEmpty] && desc.BecameEmpty) ||
		(want[sqlshape.TransitionBecameNonEmpty] && desc.BecameNonEmpty)

	if !fired {
		return nil
	}
	env := b.fire(sub, snap, DeliveryChanged, deliveredRows, &desc, nil)
	return &env
}

// occurrences reports the occurrences after the ones examined already and
// those still owed, which earlier evaluations left over or took back. Of an owed
// one the subscription stores only the key, so its row comes from the snapshot.
func (b fireBuilder) occurrences(sub *Subscription, snap EvalSnapshot, unread int64) []DeliveryEnvelope {
	owedKeys := make(map[OccurrenceKeyRef]bool, len(sub.Occurrences.Owed))
	for _, r := range sub.Occurrences.Owed {
		owedKeys[OccurrenceKeyRef{Epoch: r.OccurrenceEpoch, Seq: r.OccurrenceSeq}] = true
	}
	owed := func(r Row) bool { return owedKeys[OccurrenceKeyRef{Epoch: r.OccurrenceEpoch, Seq: r.OccurrenceSeq}] }
	if snap.OccurrenceEpoch != "" && sub.Occurrences.Epoch != "" && snap.OccurrenceEpoch != sub.Occurrences.Epoch {
		sub.Occurrences.Epoch = snap.OccurrenceEpoch
		sub.Occurrences.ExaminedThrough = 0
		sub.Occurrences.DeliveredThrough = 0
		sub.Occurrences.Owed = nil
		if snap.LatestOccurrenceSeq > 0 || hasUnexaminedOccRows(snap.Rows, 0) {
			sub.Pending.Eval = true
		}
		env := b.fire(sub, snap, DeliveryEpochReset, nil, nil, nil)
		return []DeliveryEnvelope{env}
	}
	if sub.Occurrences.Epoch == "" && snap.OccurrenceEpoch != "" {
		sub.Occurrences.Epoch = snap.OccurrenceEpoch
	}

	if snap.OldestRetainedSeq > 0 && snap.OldestRetainedSeq > sub.Occurrences.ExaminedThrough+1 {
		gapFirst := sub.Occurrences.ExaminedThrough + 1
		gapLast := snap.OldestRetainedSeq - 1
		sub.Occurrences.ExaminedThrough = gapLast
		if snap.LatestOccurrenceSeq > gapLast || hasUnexaminedOccRows(snap.Rows, gapLast) {
			sub.Pending.Eval = true
		}
		overflow := &OverflowNotice{
			Epoch:        sub.Occurrences.Epoch,
			GapFirstSeq:  gapFirst,
			GapLastSeq:   gapLast,
			EligibleLost: "unknown",
		}
		env := b.fire(sub, snap, DeliveryOverflow, nil, nil, overflow)
		return []DeliveryEnvelope{env}
	}

	var newRows []Row
	maxExamined := sub.Occurrences.ExaminedThrough
	for _, r := range snap.Rows {
		if r.OccurrenceSeq > sub.Occurrences.ExaminedThrough || owed(r) {
			newRows = append(newRows, r)
		}
		if r.OccurrenceSeq > maxExamined {
			maxExamined = r.OccurrenceSeq
		}
	}
	if snap.LatestOccurrenceSeq > maxExamined && !snap.HasMorePages {
		maxExamined = snap.LatestOccurrenceSeq
	}
	sub.Occurrences.ExaminedThrough = maxExamined

	// What is owed beyond this page stays owed. The rest is told here, or gone.
	sub.Occurrences.Owed = slices.DeleteFunc(slices.Clone(sub.Occurrences.Owed), func(r Row) bool {
		return !snap.HasMorePages || r.OccurrenceSeq <= snap.Rows[len(snap.Rows)-1].OccurrenceSeq
	})
	if len(newRows) == 0 {
		return nil
	}

	var missed *MissedInstants
	toDeliver := newRows
	if b.coalescesNewest(sub) && len(toDeliver) > 1 {
		newest := toDeliver[len(toDeliver)-1]
		missed = missedInstants(toDeliver, newest)
		toDeliver = []Row{newest}
	}

	slices.SortStableFunc(toDeliver, func(a, b Row) int { return cmp.Compare(a.OccurrenceSeq, b.OccurrenceSeq) })

	// Rows that do not fit into one fire come in the next, until the session holds
	// as much unread as it may. What is left then is read again after that.
	var fires []DeliveryEnvelope
	for len(toDeliver) > 0 {
		if sub.Repeat && unread >= MaxUnreadBytes {
			sub.Occurrences.Owed = append(toDeliver, sub.Occurrences.Owed...)
			sub.Pending.Eval = true
			break
		}
		n, size := fittingRows(toDeliver)
		unread += size
		told := toDeliver[:n]
		env := b.fire(sub, snap, DeliveryOccurrences, told, nil, nil)
		env.Missed = missed
		sub.Occurrences.DeliveredThrough = max(sub.Occurrences.DeliveredThrough, told[n-1].OccurrenceSeq)
		toDeliver = toDeliver[n:]
		fires = append(fires, env)
		if !sub.Repeat {
			fires[0].OmittedCount = len(toDeliver)
			fires[0].TotalCount += len(toDeliver)
			break
		}
	}
	if !sub.Repeat {
		sub.end(TerminalCompleted)
	}
	return fires
}

func (b fireBuilder) coalescesNewest(sub *Subscription) bool {
	if b.catalog == nil || sub.Analysis == nil {
		return false
	}
	for _, rel := range sub.Analysis.ReadRelations {
		if spec, ok := b.catalog.LookupRelation("main", rel); ok && spec.CoalesceNewest {
			return true
		}
	}
	return false
}

// missedInstants counts the due instants of rows other than the delivered one's.
func missedInstants(rows []Row, delivered Row) *MissedInstants {
	var times []time.Time
	for _, r := range rows {
		if r.DueInstant != nil && (delivered.DueInstant == nil || !r.DueInstant.Equal(*delivered.DueInstant)) {
			times = append(times, *r.DueInstant)
		}
	}
	slices.SortFunc(times, time.Time.Compare)
	times = slices.CompactFunc(times, time.Time.Equal)
	if len(times) == 0 {
		return nil
	}
	return &MissedInstants{Count: len(times), First: times[0], Last: times[len(times)-1]}
}

func hasUnexaminedOccRows(rows []Row, examinedThrough int64) bool {
	for _, r := range rows {
		if r.OccurrenceSeq > examinedThrough {
			return true
		}
	}
	return false
}

func resolveKeyIndices(columns, keyCols []string) []int {
	indices := make([]int, len(keyCols))
	for i, k := range keyCols {
		indices[i] = -1
		for ci, c := range columns {
			if strings.EqualFold(c, k) {
				indices[i] = ci
				break
			}
		}
	}
	return indices
}

// fittingRows returns how many of the first rows one fire may hold, at least
// one, and their bytes.
func fittingRows(rows []Row) (n int, size int64) {
	for i, r := range rows {
		more := r.size()
		if i > 0 && size+more > MaxFireBytes {
			return i, size
		}
		size += more
	}
	return len(rows), size
}

// fire describes one fire with the rows it is about, as many as fit. The
// caller commits it together with the evaluation that produced it.
func (b fireBuilder) fire(
	sub *Subscription,
	snap EvalSnapshot,
	reason DeliveryReason,
	rows []Row,
	change *ChangeDescription,
	overflow *OverflowNotice,
) DeliveryEnvelope {
	told, size := fittingRows(rows)
	var columns []string
	if told > 0 {
		columns = snap.Columns
	}
	total := len(rows)
	rows = rows[:told]
	return DeliveryEnvelope{
		RowBytes:              size,
		OmittedCount:          total - told,
		Handle:                sub.Handle,
		WatchID:               sub.WatchID,
		StatementHash:         sub.StatementHash,
		Mode:                  sub.Analysis.Mode,
		Reason:                reason,
		PositionToken:         opaquePositionToken(snap.Position, sub.LastEvalID),
		Complete:              snap.Complete,
		Incomplete:            snap.Gaps,
		TotalCount:            total,
		DeliveredCount:        len(rows),
		Change:                change,
		Overflow:              overflow,
		Columns:               columns,
		Rows:                  rows,
		Untrusted:             slices.ContainsFunc(rows, func(r Row) bool { return r.Untrusted }),
		VisibilityFingerprint: sub.Route.VisibilityFingerprint,
		RecipientSessionID:    sub.Route.SessionID,
		RecipientOwnerID:      sub.Route.OwnerID,
		CapturedBootID:        b.bootID,
		PresentationID:        fmt.Sprintf("pres_%s_%s", sub.WatchID, uuid.NewString()),
		DeliveredAt:           b.clock.Now(),
	}
}

func (b fireBuilder) terminalNotice(sub *Subscription, reason TerminalReason) DeliveryEnvelope {
	mode := sub.Request.Mode
	if sub.Analysis != nil {
		mode = sub.Analysis.Mode
	}
	return DeliveryEnvelope{
		Handle:                sub.Handle,
		WatchID:               sub.WatchID,
		StatementHash:         sub.StatementHash,
		Mode:                  mode,
		Reason:                DeliveryTerminal,
		TerminalReason:        reason,
		ExceededLimit:         sub.exceededLimit,
		PositionToken:         opaquePositionToken(sub.Position, sub.LastEvalID),
		Complete:              sub.Complete,
		VisibilityFingerprint: sub.Route.VisibilityFingerprint,
		RecipientSessionID:    sub.Route.SessionID,
		RecipientOwnerID:      sub.Route.OwnerID,
		CapturedBootID:        b.bootID,
		PresentationID:        fmt.Sprintf("pres_term_%s_%s", sub.WatchID, reason),
		DeliveredAt:           b.clock.Now(),
	}
}

func basisChangedInPlace(env DeliveryEnvelope, route RouteContext) DeliveryEnvelope {
	env.Reason, env.Incomplete, env.ChangesToldFrom = DeliveryBasisChanged, nil, nil
	env.Columns, env.Rows, env.RetainedBodyHandle, env.OccurrenceKeys = nil, nil, "", nil
	env.TotalCount, env.DeliveredCount, env.CompactedCount, env.OmittedCount, env.RowBytes = 0, 0, 0, 0, 0
	env.Change, env.Overflow, env.Missed = nil, nil, nil
	env.VisibilityFingerprint = route.VisibilityFingerprint
	return env
}

func opaquePositionToken(pos PositionVector, evalID int64) string {
	h := sha256.New()
	fmt.Fprintf(h, "eval:%d;", evalID)
	keys := make([]StoreKey, 0, len(pos.Entries))
	for k := range pos.Entries {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b StoreKey) int {
		return cmp.Or(strings.Compare(a.Database, b.Database), strings.Compare(a.Root, b.Root), strings.Compare(a.Store, b.Store), strings.Compare(a.Table, b.Table))
	})
	for _, k := range keys {
		fmt.Fprintf(h, "%q.%q.%q.%q=%d;", k.Database, k.Root, k.Store, k.Table, pos.Entries[k])
	}
	return "pos_" + hex.EncodeToString(h.Sum(nil))[:16]
}
