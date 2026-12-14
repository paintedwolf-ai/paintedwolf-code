package sessions

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/repochange"
)

const (
	// maxPendingBatchPaths matches the debouncer's per-batch path cap.
	maxPendingBatchPaths = 65536
	// maxPendingBatchEvents bounds queued generation metadata per root stream.
	maxPendingBatchEvents = 4096
)

const reasonPendingOverflow = "pending_overflow"

// credentialPendingStream holds one bounded accumulating batch for either the
// shared worktree stream or the credential-only stream.
type credentialPendingStream struct {
	events           []queuedCredentialEvent
	age              credentialQueueAge
	uniquePaths      map[string]struct{}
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

func (s *credentialPendingStream) reset() {
	s.events = nil
	s.age = credentialQueueAge{}
	s.uniquePaths = nil
	s.overflowed = false
	s.overflowEpoch = repochange.Epoch{}
	s.overflowEarliest = 0
	s.overflowQueuedAt = time.Time{}
}

func (s *credentialPendingStream) enqueue(ev repochange.Event, now time.Time, caseInsensitive bool) {
	evEpoch := eventEpoch(ev)
	if s.overflowed {
		s.recordOverflowEpoch(ev, evEpoch, now)
		return
	}
	if len(s.events) >= maxPendingBatchEvents {
		s.collapseToOverflow(ev, evEpoch, now)
		return
	}
	keys := eventAliasKeys(ev, caseInsensitive)
	if len(s.uniquePaths)+len(keys) > maxPendingBatchPaths {
		added := 0
		for _, k := range keys {
			if _, ok := s.uniquePaths[k]; !ok {
				added++
			}
		}
		if len(s.uniquePaths)+added > maxPendingBatchPaths {
			s.collapseToOverflow(ev, evEpoch, now)
			return
		}
	}
	at, found := slices.BinarySearchFunc(s.events, ev.WorktreeEpoch, func(queued queuedCredentialEvent, value uint64) int {
		return compareUint(queued.event.WorktreeEpoch, value)
	})
	if found && s.events[at].event.EpochBootID == ev.EpochBootID && s.events[at].event.Kind == ev.Kind {
		// Merge duplicate epoch delivery conservatively instead of duplicating queue entries.
		if hasResyncChange(ev) || ev.DebounceCollapsed {
			s.events[at].event = ev
		}
		return
	}
	if s.uniquePaths == nil && len(keys) > 0 {
		s.uniquePaths = make(map[string]struct{}, len(keys))
	}
	for _, k := range keys {
		s.uniquePaths[k] = struct{}{}
	}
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
	s.uniquePaths = nil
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
		drop := eventEpoch(item.event).BootID == cut.BootID && item.event.WorktreeEpoch <= cut.Value
		if drop {
			s.age.remove(item.ageSeq)
			discarded++
		}
		return drop
	})
	if len(s.events) == 0 {
		s.uniquePaths = nil
	}
	if s.overflowed && s.overflowEpoch.BootID == cut.BootID && s.overflowEpoch.Value <= cut.Value {
		s.overflowed = false
		s.overflowEpoch = repochange.Epoch{}
		s.overflowEarliest = 0
		s.overflowQueuedAt = time.Time{}
		discarded++
	}
	return discarded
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

func pathAliasKey(rel string, caseInsensitive bool) string {
	if caseInsensitive {
		return strings.ToLower(rel)
	}
	return rel
}

func defaultCaseInsensitiveFS() bool {
	return runtime.GOOS == "darwin" || runtime.GOOS == "windows"
}

func eventAliasKeys(ev repochange.Event, caseInsensitive bool) []string {
	if len(ev.Changes) > 0 {
		out := make([]string, 0, len(ev.Changes))
		for _, ch := range ev.Changes {
			if norm := normalizeBatchRelPath(ch.Path); norm != "" {
				out = append(out, pathAliasKey(norm, caseInsensitive))
			}
		}
		return out
	}
	out := make([]string, 0, len(ev.Paths))
	for _, p := range ev.Paths {
		if norm := normalizeBatchRelPath(p); norm != "" {
			out = append(out, pathAliasKey(norm, caseInsensitive))
		}
	}
	return out
}

func isCredentialCandidatePath(rel string, caseInsensitive bool) bool {
	if protectedpath.IsCredentialFile(rel) {
		return true
	}
	if caseInsensitive {
		return protectedpath.IsCredentialFile(strings.ToLower(rel))
	}
	return false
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
		if isCredentialCandidatePath(norm, root.caseInsensitive) || root.hasKnownMatchLocked(norm) {
			return false
		}
	}
	return true
}

// deduplicateScopes coalesces overlapping root-relative scopes using segment
// boundaries and the root's filesystem alias rules. A subtree subsumes its
// descendants; a file is never treated as a subtree by raw string prefix.
func deduplicateScopes(paths []string, caseInsensitive bool) []string {
	if len(paths) == 0 {
		return nil
	}
	type entry struct {
		path  string
		alias string
		depth int
	}
	items := make([]entry, 0, len(paths))
	for _, raw := range paths {
		norm := normalizeBatchRelPath(raw)
		if norm == "" {
			continue
		}
		if norm == "." {
			return []string{"."}
		}
		items = append(items, entry{
			path:  norm,
			alias: pathAliasKey(norm, caseInsensitive),
			depth: strings.Count(norm, "/"),
		})
	}
	slices.SortFunc(items, func(a, b entry) int {
		if a.depth != b.depth {
			return a.depth - b.depth
		}
		return strings.Compare(a.alias, b.alias)
	})
	kept := make([]entry, 0, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		subsumed := false
		for _, parent := range kept {
			if item.alias == parent.alias || strings.HasPrefix(item.alias, parent.alias+"/") {
				subsumed = true
				break
			}
		}
		if !subsumed {
			kept = append(kept, item)
			out = append(out, item.path)
		}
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
	cause     string
	reason    string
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
			stream.age.remove(item.ageSeq)
			stream.events = stream.events[1:]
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
		stream.age.remove(item.ageSeq)
		stream.events = stream.events[1:]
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
			if len(stream.events) == 0 {
				stream.uniquePaths = nil
			}
			return res
		}
		if res.cause == "" {
			res.cause = fullCause
			res.reason = fullReason
		}
	}
	if len(stream.events) == 0 {
		stream.uniquePaths = nil
	}
	if consumed == 0 {
		if stream.overflowed {
			res.kind = frozenFull
			res.cause = "overflow"
			res.reason = reasonPendingOverflow
			return res
		}
		res.kind = frozenNone
		return res
	}
	if len(scopes) > 0 {
		deduped := deduplicateScopes(scopes, root.caseInsensitive)
		if len(deduped) == 1 && deduped[0] == "." {
			res.kind = frozenFull
			res.cause = "full_requested"
			if res.reason == "" {
				res.reason = reasonFullRequested
			}
			return res
		}
		res.kind = frozenDelta
		res.paths = deduped
		if isCredStream {
			res.cause = "credential_delta"
		} else {
			res.cause = "worktree_delta"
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
) (kind frozenBatchKind, cause, reason string, openingEpoch uint64) {
	reason = producerReasonForEvent(ev)
	switch ev.Kind {
	case repochange.IndexChanged:
		return frozenEpochOnly, "index_only", reason, ev.OpenedEpoch
	case repochange.HeadMoved:
		if !isCredStream && cov.Complete && !root.coverageInvalid(cov, now) {
			return frozenEpochOnly, "head_covered", reason, ev.OpenedEpoch
		}
		return frozenFull, "full_requested", reason, 0
	case repochange.WorktreeChanged:
		if ev.DebounceCollapsed {
			return frozenFull, "resync", string(repochange.CauseDebounceCollapse), 0
		}
		if hasResyncChange(ev) {
			if !isCredStream {
				if opening, ok := canSuppressOpeningLocked(root, ev, cov); ok {
					return frozenEpochOnly, "opening_suppressed", reason, opening.Epoch.Value
				}
			}
			return frozenFull, "resync", reason, 0
		}
		if isProvenIrrelevantContent(root, ev) {
			return frozenEpochOnly, "irrelevant_content", reason, ev.OpenedEpoch
		}
		if !appendEventScopesLocked(root, ev, scopes) {
			return frozenFull, "full_requested", reason, 0
		}
		return frozenDelta, "", reason, ev.OpenedEpoch
	default:
		return frozenFull, "full_requested", reason, 0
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
				!isCredentialCandidatePath(norm, root.caseInsensitive) &&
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
	root.counts.epochOnlySteps++
	root.trace.stepSeq++
	streamName := "shared"
	if isCredStream {
		streamName = "credential"
	}
	rec := credentialStepRecord{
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
		CoverageCause:            "irrelevant_content",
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
func drainIrrelevantPrefixLocked(root *credentialRoot, isCredStream bool) int {
	if !root.ready || root.err != nil || root.full {
		return 0
	}
	stream := &root.pending
	cursor := root.epoch
	if isCredStream {
		stream = &root.credPending
		cursor = root.credEpoch
	}
	drained := 0
	for len(stream.events) > 0 {
		item := stream.events[0]
		ev := item.event
		evEpoch := eventEpoch(ev)
		if evEpoch.BootID == cursor.BootID && evEpoch.Value <= cursor.Value {
			stream.age.remove(item.ageSeq)
			stream.events = stream.events[1:]
			continue
		}
		if !ev.ContiguousAfter(cursor) || !isProvenIrrelevantContent(root, ev) {
			break
		}
		stream.age.remove(item.ageSeq)
		stream.events = stream.events[1:]
		cursor = evEpoch
		drained++
	}
	if len(stream.events) == 0 {
		stream.uniquePaths = nil
	}
	if drained > 0 {
		if isCredStream {
			root.credEpoch = cursor
		} else {
			root.epoch = cursor
		}
		root.counts.epochOnlySteps += int64(drained)
	}
	return drained
}
