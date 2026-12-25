package sessions

import (
	"container/heap"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/repochange"
)

const (
	// maxPendingBatchPaths bounds both unique paths and total retained path
	// occurrences per root stream at the debouncer's per-flush cap.
	maxPendingBatchPaths = repochange.MaxDebouncePaths
	// maxPendingBatchEvents bounds queued generation metadata per root stream.
	maxPendingBatchEvents = 4096
)

// credentialPendingStream holds one bounded accumulating batch for either the
// shared worktree stream or the credential-only stream.
type credentialPendingStream struct {
	events           []queuedCredentialEvent
	age              credentialQueueAge
	totalPaths       int
	overflowed       bool
	overflowEpoch    repochange.Epoch
	overflowEarliest uint64
	overflowQueuedAt time.Time
}

func (s *credentialPendingStream) len() int {
	n := len(s.events)
	if s.overflowed {
		n++
	}
	return n
}

func (s *credentialPendingStream) empty() bool {
	return len(s.events) == 0 && !s.overflowed
}

func (s *credentialPendingStream) oldestAgeMS(now time.Time) int64 {
	oldest := s.age.oldestAgeMS(now)
	if s.overflowed && !s.overflowQueuedAt.IsZero() {
		ov := max(int64(0), now.Sub(s.overflowQueuedAt).Milliseconds())
		if ov > oldest {
			return ov
		}
	}
	return oldest
}

func eventPathCount(ev repochange.Event) int {
	if len(ev.Changes) > 0 {
		return len(ev.Changes)
	}
	return len(ev.Paths)
}

func (s *credentialPendingStream) enqueue(ev repochange.Event, now time.Time) {
	evEpoch := eventEpoch(ev)
	if s.overflowed {
		s.recordOverflowEpoch(ev, evEpoch, now)
		return
	}
	evPaths := eventPathCount(ev)
	if len(s.events) >= maxPendingBatchEvents || s.totalPaths+evPaths > maxPendingBatchPaths {
		s.collapseToOverflow(ev, evEpoch, now)
		return
	}
	at, found := slices.BinarySearchFunc(s.events, ev.WorktreeEpoch, func(queued queuedCredentialEvent, value uint64) int {
		return compareUint(queued.event.WorktreeEpoch, value)
	})
	if found && s.events[at].event.EpochBootID == ev.EpochBootID && s.events[at].event.Kind == ev.Kind {
		// Merge duplicate epoch delivery conservatively instead of duplicating queue entries.
		if hasResyncChange(ev) || ev.DebounceCollapsed {
			s.totalPaths -= eventPathCount(s.events[at].event)
			s.events[at].event = ev
			s.totalPaths += evPaths
		}
		return
	}
	s.totalPaths += evPaths
	seq := s.age.push(now)
	s.events = slices.Insert(s.events, at, queuedCredentialEvent{event: ev, queuedAt: now, ageSeq: seq})
}

func (s *credentialPendingStream) collapseToOverflow(ev repochange.Event, evEpoch repochange.Epoch, now time.Time) {
	high := evEpoch
	earliest := eventEarliestEpoch(ev)
	oldest := now
	for _, item := range s.events {
		ie := eventEpoch(item.event)
		if high.BootID == "" || (ie.BootID == high.BootID && ie.Value > high.Value) {
			high = ie
		}
		if e := eventEarliestEpoch(item.event); e != 0 && (earliest == 0 || e < earliest) {
			earliest = e
		}
		if !item.queuedAt.IsZero() && (oldest.IsZero() || item.queuedAt.Before(oldest)) {
			oldest = item.queuedAt
		}
	}
	s.events = nil
	s.age = credentialQueueAge{}
	s.totalPaths = 0
	s.overflowed = true
	s.overflowEpoch = high
	s.overflowEarliest = earliest
	s.overflowQueuedAt = oldest
}

func (s *credentialPendingStream) recordOverflowEpoch(ev repochange.Event, evEpoch repochange.Epoch, now time.Time) {
	if s.overflowEpoch.BootID == "" || evEpoch.BootID != s.overflowEpoch.BootID || evEpoch.Value > s.overflowEpoch.Value {
		s.overflowEpoch = evEpoch
	}
	if e := eventEarliestEpoch(ev); e != 0 && (s.overflowEarliest == 0 || e < s.overflowEarliest) {
		s.overflowEarliest = e
	}
	if s.overflowQueuedAt.IsZero() {
		s.overflowQueuedAt = now
	}
}

func (s *credentialPendingStream) discardUpTo(cut repochange.Epoch) int {
	discarded := 0
	s.events = slices.DeleteFunc(s.events, func(item queuedCredentialEvent) bool {
		evBoot := item.event.EpochBootID
		drop := evBoot == "" || evBoot != cut.BootID || item.event.WorktreeEpoch <= cut.Value
		if drop {
			s.age.remove(item.ageSeq)
			s.totalPaths -= eventPathCount(item.event)
			discarded++
		}
		return drop
	})
	if len(s.events) == 0 || s.totalPaths < 0 {
		s.totalPaths = 0
	}
	if s.overflowed && (s.overflowEpoch.BootID == "" || s.overflowEpoch.BootID != cut.BootID || s.overflowEpoch.Value <= cut.Value) {
		s.overflowed = false
		s.overflowEpoch = repochange.Epoch{}
		s.overflowEarliest = 0
		s.overflowQueuedAt = time.Time{}
		discarded++
	}
	return discarded
}

func (s *credentialPendingStream) popFront() {
	item := s.events[0]
	s.age.remove(item.ageSeq)
	s.events = s.events[1:]
	s.totalPaths -= eventPathCount(item.event)
	if len(s.events) == 0 || s.totalPaths < 0 {
		s.totalPaths = 0
	}
}

func eventEarliestEpoch(ev repochange.Event) uint64 {
	if ev.FirstWorktreeEpoch != 0 {
		return ev.FirstWorktreeEpoch
	}
	return ev.WorktreeEpoch
}

func normalizeBatchRelPath(raw string) string {
	clean := filepath.ToSlash(filepath.Clean(raw))
	if clean == "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return ""
	}
	return clean
}

// isProvenIrrelevantContent reports whether ev is strictly a content-only edit
// to ordinary regular files with no credential match and no prior binding.
// Requires i.mu.
func isProvenIrrelevantContent(root *credentialRoot, ev repochange.Event) bool {
	if ev.Kind != repochange.WorktreeChanged || ev.DebounceCollapsed || len(ev.Changes) == 0 {
		return false
	}
	for _, ch := range ev.Changes {
		if ch.Kind != repochange.WorktreeChangeContent {
			return false
		}
		norm := normalizeBatchRelPath(ch.Path)
		if norm == "" || norm == "." {
			return false
		}
		if protectedpath.MayHoldReadableCredentials(norm) || root.hasKnownMatchLocked(norm) {
			return false
		}
	}
	return true
}

// comparePathSegments orders normalized slash-separated paths so every
// descendant of a directory sorts immediately after that directory and before
// any sibling sharing a non-segment prefix (e.g. "a" < "a/b" < "a-b" < "a.env").
func comparePathSegments(a, b string) int {
	n := min(len(a), len(b))
	for idx := range n {
		ca, cb := a[idx], b[idx]
		if ca == cb {
			continue
		}
		if ca == '/' {
			return -1
		}
		if cb == '/' {
			return 1
		}
		if ca < cb {
			return -1
		}
		return 1
	}
	return len(a) - len(b)
}

func isSegmentSubsumed(candidate, parent string) bool {
	if candidate == parent {
		return true
	}
	return len(candidate) > len(parent) && candidate[len(parent)] == '/' && strings.HasPrefix(candidate, parent)
}

// deduplicateScopes coalesces overlapping root-relative scopes in O(N log N)
// time using segment boundaries while preserving distinct spellings when
// filesystem aliasing is unproven. A subtree subsumes its descendants; a file
// is never treated as a subtree by raw string prefix.
func deduplicateScopes(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(paths))
	for _, raw := range paths {
		norm := normalizeBatchRelPath(raw)
		if norm == "" {
			continue
		}
		if norm == "." {
			return []string{"."}
		}
		normalized = append(normalized, norm)
	}
	if len(normalized) == 0 {
		return nil
	}
	slices.SortFunc(normalized, comparePathSegments)
	out := make([]string, 0, len(normalized))
	for _, p := range normalized {
		if len(out) > 0 && isSegmentSubsumed(p, out[len(out)-1]) {
			continue
		}
		out = append(out, p)
	}
	return out
}

type frozenBatchKind uint8

const (
	frozenNone frozenBatchKind = iota
	frozenGap
	frozenFull
	frozenEpochOnly
	frozenDelta
)

type frozenBatchResult struct {
	kind      frozenBatchKind
	epoch     repochange.Epoch
	earliest  uint64
	opening   uint64
	cause     credentialStepCause
	reason    credentialProducerReason
	paths     []string
	qSize     int
	oldestMS  int64
	discarded int
}

// freezeContiguousBatchLocked freezes the largest published contiguous prefix
// from stream since prior without waiting for global quiet. Requires i.mu.
func freezeContiguousBatchLocked(
	root *credentialRoot,
	stream *credentialPendingStream,
	prior repochange.Epoch,
	cov repochange.CredentialWatchCoverage,
	isCredStream bool,
	now time.Time,
) frozenBatchResult {
	res := frozenBatchResult{
		qSize:    stream.len(),
		oldestMS: stream.oldestAgeMS(now),
	}
	cursor := prior
	consumed := 0
	var scopes []string
	for len(stream.events) > 0 {
		item := stream.events[0]
		ev := item.event
		evEpoch := eventEpoch(ev)
		if evEpoch.BootID == cursor.BootID && evEpoch.Value <= cursor.Value {
			stream.popFront()
			res.discarded++
			continue
		}
		if !ev.ContiguousAfter(cursor) {
			if consumed == 0 {
				res.kind = frozenGap
				return res
			}
			break
		}
		stream.popFront()
		consumed++
		if res.earliest == 0 {
			res.earliest = eventEarliestEpoch(ev)
		}
		cursor = evEpoch
		res.epoch = evEpoch
		action, fullCause, fullReason, openingEpoch := classifyContiguousEventLocked(root, ev, cov, isCredStream, now, &scopes)
		if openingEpoch != 0 {
			res.opening = openingEpoch
		}
		if action == frozenFull {
			res.kind = frozenFull
			res.cause = fullCause
			res.reason = fullReason
			return res
		}
		if res.cause == causeNone {
			res.cause = fullCause
			res.reason = fullReason
		}
	}
	if consumed == 0 {
		if stream.overflowed {
			res.kind = frozenFull
			res.cause = causeOverflow
			res.reason = reasonPendingOverflow
			return res
		}
		res.kind = frozenNone
		return res
	}
	if len(scopes) > 0 {
		deduped := deduplicateScopes(scopes)
		if len(deduped) == 1 && deduped[0] == "." {
			res.kind = frozenFull
			res.cause = causeFullRequested
			if res.reason == reasonNone {
				res.reason = reasonFullRequested
			}
			return res
		}
		res.kind = frozenDelta
		res.paths = deduped
		if isCredStream {
			res.cause = causeCredentialDelta
		} else {
			res.cause = causeWorktreeDelta
		}
		return res
	}
	res.kind = frozenEpochOnly
	return res
}

func classifyContiguousEventLocked(
	root *credentialRoot,
	ev repochange.Event,
	cov repochange.CredentialWatchCoverage,
	isCredStream bool,
	now time.Time,
	scopes *[]string,
) (kind frozenBatchKind, cause credentialStepCause, reason credentialProducerReason, openingEpoch uint64) {
	reason = producerReasonForEvent(ev)
	switch ev.Kind {
	case repochange.IndexChanged:
		return frozenEpochOnly, causeIndexOnly, reason, ev.Opening.Epoch.Value
	case repochange.HeadMoved:
		if !isCredStream && cov.Complete && !root.coverageInvalid(cov, now) {
			return frozenEpochOnly, causeHeadCovered, reason, ev.Opening.Epoch.Value
		}
		return frozenFull, causeFullRequested, reason, 0
	case repochange.WorktreeChanged:
		if ev.DebounceCollapsed {
			return frozenFull, causeResync, reasonDebounceCollapse, 0
		}
		if hasResyncChange(ev) {
			if !isCredStream {
				if opening, ok := canSuppressOpeningLocked(root, ev, cov); ok {
					return frozenEpochOnly, causeOpeningSuppressed, reason, opening.Epoch.Value
				}
			}
			return frozenFull, causeResync, reason, 0
		}
		if isProvenIrrelevantContent(root, ev) {
			return frozenEpochOnly, causeIrrelevantContent, reason, ev.Opening.Epoch.Value
		}
		if !appendEventScopesLocked(root, ev, scopes) {
			return frozenFull, causeFullRequested, reason, 0
		}
		return frozenDelta, causeNone, reason, ev.Opening.Epoch.Value
	default:
		return frozenFull, causeFullRequested, reason, 0
	}
}

// appendEventScopesLocked extracts affected paths from a non-resync WorktreeChanged
// event. It returns false when the event requires a full root walk.
func appendEventScopesLocked(root *credentialRoot, ev repochange.Event, scopes *[]string) bool {
	if len(ev.Changes) > 0 {
		for _, ch := range ev.Changes {
			norm := normalizeBatchRelPath(ch.Path)
			if norm == "" || norm == "." {
				return false
			}
			if ch.Kind == repochange.WorktreeChangeContent &&
				!protectedpath.MayHoldReadableCredentials(norm) &&
				!root.hasKnownMatchLocked(norm) {
				continue
			}
			*scopes = append(*scopes, norm)
		}
		return true
	}
	if len(ev.Paths) == 0 {
		return false
	}
	for _, raw := range ev.Paths {
		norm := normalizeBatchRelPath(raw)
		if norm == "" || norm == "." {
			return false
		}
		*scopes = append(*scopes, norm)
	}
	return true
}

// tryAdvanceIrrelevantLocked synchronously advances root's committed epoch for
// a proven-irrelevant content-only event when no walk or prior pending batch
// sits ahead of it. Requires i.mu.
func tryAdvanceIrrelevantLocked(root *credentialRoot, ev repochange.Event, isCredStream bool) (credentialStepRecord, bool) {
	if !root.ready || root.err != nil || root.full || root.applying {
		return credentialStepRecord{}, false
	}
	if !isProvenIrrelevantContent(root, ev) {
		return credentialStepRecord{}, false
	}
	stream := &root.pending
	committed := root.epoch
	if isCredStream {
		stream = &root.credPending
		committed = root.credEpoch
	}
	if !stream.empty() || !ev.ContiguousAfter(committed) {
		return credentialStepRecord{}, false
	}
	nextEpoch := eventEpoch(ev)
	if isCredStream {
		root.credEpoch = nextEpoch
	} else {
		root.epoch = nextEpoch
	}
	root.trace.stepSeq++
	streamName := "shared"
	if isCredStream {
		streamName = "credential"
	}
	rec := credentialStepRecord{
		Phase:                    credentialPhaseAdvance,
		ProjectID:                root.projectID,
		RootID:                   root.id,
		Stream:                   streamName,
		TriggerStream:            streamName,
		JobSeq:                   root.trace.owner.jobSeq,
		StepNumber:               root.trace.stepSeq,
		InputEpoch:               committed.Value,
		StartEpoch:               committed.Value,
		EndEpoch:                 nextEpoch.Value,
		EpochBootID:              nextEpoch.BootID,
		CoverageCause:            causeIrrelevantContent,
		ProducerReason:           producerReasonForEvent(ev),
		SelectedScope:            scopeEpochOnly,
		EarliestRepresentedEpoch: eventEarliestEpoch(ev),
	}
	if isCredStream {
		rec.CredInputEpoch = committed.Value
		rec.CredEndEpoch = nextEpoch.Value
		rec.CredEpochBootID = nextEpoch.BootID
	}
	return rec, true
}

// drainIrrelevantPrefixLocked advances any contiguous prefix of proven-irrelevant
// content-only events accumulated while a step was active. Requires i.mu.
func drainIrrelevantPrefixLocked(root *credentialRoot, isCredStream bool) {
	if !root.ready || root.err != nil || root.full {
		return
	}
	stream := &root.pending
	cursor := root.epoch
	if isCredStream {
		stream = &root.credPending
		cursor = root.credEpoch
	}
	drained := false
	for len(stream.events) > 0 {
		item := stream.events[0]
		ev := item.event
		evEpoch := eventEpoch(ev)
		if evEpoch.BootID == cursor.BootID && evEpoch.Value <= cursor.Value {
			stream.popFront()
			continue
		}
		if !ev.ContiguousAfter(cursor) || !isProvenIrrelevantContent(root, ev) {
			break
		}
		stream.popFront()
		cursor = evEpoch
		drained = true
	}
	if drained {
		if isCredStream {
			root.credEpoch = cursor
		} else {
			root.epoch = cursor
		}
	}
}

func eventEpoch(event repochange.Event) repochange.Epoch {
	return repochange.Epoch{BootID: event.EpochBootID, Value: event.WorktreeEpoch}
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// changed queues or synchronously advances a shared-stream watcher event.
func (i *credentialIndex) changed(ctx context.Context, event repochange.Event) {
	i.handleChanged(ctx, event, false)
}

// credentialChanged queues or synchronously advances a credential-only event.
func (i *credentialIndex) credentialChanged(ctx context.Context, event repochange.Event) {
	i.handleChanged(ctx, event, true)
}

func (i *credentialIndex) handleChanged(ctx context.Context, event repochange.Event, isCredStream bool) {
	var syncRecords []credentialStepRecord
	i.mu.Lock()
	now := i.now()
	for _, root := range i.roots {
		// Idle failed or unready roots get a full pass at their next admission/recovery.
		if root.withdrawn || (!root.ready && !root.running) || (!root.running && root.err != nil) || !sameCredentialRootDir(root.path, event.ProjectDir) {
			continue
		}
		if rec, advanced := tryAdvanceIrrelevantLocked(root, event, isCredStream); advanced {
			i.signal(root)
			syncRecords = append(syncRecords, rec)
			continue
		}
		if isCredStream {
			root.credPending.enqueue(event, now)
		} else {
			root.pending.enqueue(event, now)
		}
		i.schedule(ctx, root)
	}
	i.mu.Unlock()
	for _, rec := range syncRecords {
		i.recordStep(ctx, rec)
	}
}

type queuedCredentialEvent struct {
	event    repochange.Event
	queuedAt time.Time
	ageSeq   uint64
}

type queuedAgeEntry struct {
	at  time.Time
	seq uint64
}

type queuedAgeHeap []queuedAgeEntry

func (h queuedAgeHeap) Len() int { return len(h) }

func (h queuedAgeHeap) Less(a, b int) bool {
	if h[a].at.Equal(h[b].at) {
		return h[a].seq < h[b].seq
	}
	return h[a].at.Before(h[b].at)
}

func (h queuedAgeHeap) Swap(a, b int) { h[a], h[b] = h[b], h[a] }

func (h *queuedAgeHeap) Push(x any) { *h = append(*h, x.(queuedAgeEntry)) }

func (h *queuedAgeHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// credentialQueueAge tracks the oldest live queued event in O(log n) push and O(1) amortized peek.
type credentialQueueAge struct {
	nextSeq uint64
	entries queuedAgeHeap
	live    map[uint64]struct{}
}

func (a *credentialQueueAge) push(at time.Time) uint64 {
	a.nextSeq++
	seq := a.nextSeq
	if a.live == nil {
		a.live = make(map[uint64]struct{})
	}
	a.live[seq] = struct{}{}
	heap.Push(&a.entries, queuedAgeEntry{at: at, seq: seq})
	return seq
}

func (a *credentialQueueAge) remove(seq uint64) {
	if seq == 0 || a.live == nil {
		return
	}
	delete(a.live, seq)
	if len(a.live) == 0 {
		a.entries = a.entries[:0]
	}
}

func (a *credentialQueueAge) oldestAgeMS(now time.Time) int64 {
	for len(a.entries) > 0 {
		top := a.entries[0]
		if _, ok := a.live[top.seq]; ok {
			if top.at.IsZero() {
				return 0
			}
			return max(int64(0), now.Sub(top.at).Milliseconds())
		}
		heap.Pop(&a.entries)
	}
	return 0
}
