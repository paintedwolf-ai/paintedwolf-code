package workerrecords

import (
	"container/list"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// Workspace preparations a later round's frame names.
const (
	WorkspaceRetained  = "retained"
	WorkspaceRefreshed = "refreshed"
	WorkspaceReset     = "reset"
	// WorkspaceRestarted is a workspace prepared for this round, because the
	// last one ended before any of its work was kept.
	WorkspaceRestarted = "restarted"
)

// Bounds keep a worker's round frame and its resident cache bounded across
// long conversations and many workers.
const (
	MaxFrameEarlierResults   = 64
	MaxFrameInstructions     = 64
	MaxFrameInstructionBytes = 16 * 1024
	MaxCachedRoundFrames     = 64
)

// RoundFrame is what every request of a worker's running round carries: its
// task charter, the instructions the round received, and on a later round
// how its workspace was prepared and what became of its last changes.
type RoundFrame struct {
	WorkerID  string
	Ordinal   int64
	JobID     string
	StartedBy api.WorkerRoundStartedBy
	Charter   api.WorkerTaskCharter
	// BriefDoneIn is the earlier round that completed the charter; zero while
	// the charter is still the task. The instructions are then the task, and a
	// round the host continued keeps those of the round before it.
	BriefDoneIn         int64
	Instructions        []Message
	InstructionsOmitted int
	// Workspace is retained, refreshed, reset or restarted; empty on a first round.
	Workspace string
	// PriorChange is landed, undone, rejected, shelved or open for the latest
	// earlier round that changed files; empty when none did.
	PriorChange string
	// StartRejected reports that the workspace was prepared without the result
	// the worker was started on, because a rejection took it out.
	StartRejected bool
	// EarlierResults are the handles of the worker's settled rounds, oldest
	// first: the results a later report may cite.
	EarlierResults []string
	// ResultsAhead is the worker's current bound on unhandled results.
	ResultsAhead int64
	// UnhandledResults is the count of this worker's results neither accounted
	// for nor landed, rejected, or shelved.
	UnhandledResults int64
}

func cloneRoundFrame(f RoundFrame) RoundFrame {
	f.Instructions = append([]Message(nil), f.Instructions...)
	for i := range f.Instructions {
		f.Instructions[i].ReplyTo = append([]int64(nil), f.Instructions[i].ReplyTo...)
	}
	f.EarlierResults = append([]string(nil), f.EarlierResults...)
	f.Charter.KnownFacts = slices.Clone(f.Charter.KnownFacts)
	f.Charter.Constraints = slices.Clone(f.Charter.Constraints)
	f.Charter.DoneWhen = slices.Clone(f.Charter.DoneWhen)
	f.Charter.ContextRefs = slices.Clone(f.Charter.ContextRefs)
	return f
}

type roundFrameRevKey struct {
	WorkerID         string
	UpdatedAt        string
	Charter          string
	NextRoundOrd     int64
	NextMessageSeq   int64
	RoundOrdinal     int64
	RoundJobID       string
	StartedBy        string
	PrepGeneration   int64
	PrepCreatedAt    string
	PriorResultID    string
	PriorSettledAt   string
	PriorChange      string
	ResultsAhead     int64
	UnhandledResults int64
}

type roundFrameCacheEntry struct {
	workerID string
	key      roundFrameRevKey
	frame    RoundFrame
}

type roundFrameCache struct {
	mu      sync.Mutex
	maxSize int
	lru     *list.List
	items   map[string]*list.Element
	hits    uint64
	misses  uint64
}

func newRoundFrameCache(maxSize int) *roundFrameCache {
	if maxSize <= 0 {
		maxSize = MaxCachedRoundFrames
	}
	return &roundFrameCache{
		maxSize: maxSize,
		lru:     list.New(),
		items:   make(map[string]*list.Element, maxSize),
	}
}

func (c *roundFrameCache) get(key roundFrameRevKey) (RoundFrame, bool) {
	if c == nil {
		return RoundFrame{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key.WorkerID]
	if !ok {
		c.misses++
		return RoundFrame{}, false
	}
	entry := el.Value.(*roundFrameCacheEntry)
	if entry.key != key {
		c.lru.Remove(el)
		delete(c.items, key.WorkerID)
		c.misses++
		return RoundFrame{}, false
	}
	c.lru.MoveToFront(el)
	c.hits++
	return cloneRoundFrame(entry.frame), true
}

func (c *roundFrameCache) put(key roundFrameRevKey, frame RoundFrame) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	stored := cloneRoundFrame(frame)
	if el, ok := c.items[key.WorkerID]; ok {
		entry := el.Value.(*roundFrameCacheEntry)
		entry.key = key
		entry.frame = stored
		c.lru.MoveToFront(el)
		return
	}
	el := c.lru.PushFront(&roundFrameCacheEntry{workerID: key.WorkerID, key: key, frame: stored})
	c.items[key.WorkerID] = el
	for c.lru.Len() > c.maxSize {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		c.lru.Remove(oldest)
		delete(c.items, oldest.Value.(*roundFrameCacheEntry).workerID)
	}
}

func (c *roundFrameCache) delete(workerID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[workerID]; ok {
		c.lru.Remove(el)
		delete(c.items, workerID)
	}
}

// RoundFrame reads the frame of the running round of the worker whose child
// session the actor runs in. ok is false when it has no running round.
func (s *Store) RoundFrame(ctx context.Context, actor Actor) (RoundFrame, bool, error) {
	w, err := s.Self(ctx, actor)
	if err != nil {
		if w.Damage != nil {
			s.frameCache.delete(w.ID)
		}
		return RoundFrame{}, false, err
	}
	current, err := s.q.GetUnsettledWorkerRound(ctx, w.ID)
	if db.IsNoRows(err) {
		s.frameCache.delete(w.ID)
		return RoundFrame{}, false, nil
	}
	if err != nil {
		return RoundFrame{}, false, err
	}
	charter, err := encodeCharter(w.Charter)
	if err != nil {
		return RoundFrame{}, false, err
	}
	unhandled, err := s.q.CountWorkerUnhandledResults(ctx, w.ID)
	if err != nil {
		return RoundFrame{}, false, err
	}
	rev := roundFrameRevKey{
		WorkerID:         w.ID,
		UpdatedAt:        w.UpdatedAt,
		Charter:          charter,
		NextRoundOrd:     w.NextRoundOrdinal,
		NextMessageSeq:   w.NextMessageSeq,
		RoundOrdinal:     current.Ordinal,
		RoundJobID:       current.JobID,
		StartedBy:        current.StartedBy,
		ResultsAhead:     w.ResultsAhead,
		UnhandledResults: unhandled,
	}
	prep, prepErr := s.q.GetLatestWorkerWorkspacePreparation(ctx, w.ID)
	if prepErr != nil && !db.IsNoRows(prepErr) {
		return RoundFrame{}, false, prepErr
	}
	if prepErr == nil {
		rev.PrepGeneration = prep.Generation
		rev.PrepCreatedAt = prep.CreatedAt
	}
	if current.Ordinal > 1 {
		prior, pErr := s.q.GetLatestSettledChangedWorkerRoundBefore(ctx, db.GetLatestSettledChangedWorkerRoundBeforeParams{
			WorkerID: w.ID, BeforeOrdinal: current.Ordinal,
		})
		if pErr != nil && !db.IsNoRows(pErr) {
			return RoundFrame{}, false, pErr
		}
		if pErr == nil {
			rev.PriorResultID = prior.ResultID
			rev.PriorSettledAt = prior.SettledAt
			rev.PriorChange = CurrentChange(prior.ChangeState, prior.UndoneAt)
		}
	}
	if cached, ok := s.frameCache.get(rev); ok {
		return cached, true, nil
	}
	frame := RoundFrame{
		WorkerID:         w.ID,
		Ordinal:          current.Ordinal,
		JobID:            current.JobID,
		StartedBy:        api.WorkerRoundStartedBy(current.StartedBy),
		Charter:          w.Charter,
		PriorChange:      rev.PriorChange,
		StartRejected:    prepErr == nil && prep.StartLeftOut != 0,
		ResultsAhead:     w.ResultsAhead,
		UnhandledResults: unhandled,
	}
	frame.BriefDoneIn, frame.Instructions, frame.InstructionsOmitted, err = s.roundTask(ctx, w.ID, w.Charter.Goal, current.Ordinal)
	if err != nil {
		return RoundFrame{}, false, err
	}
	if err := attachReplyMetadata(ctx, s.q, w.ID, frame.Instructions); err != nil {
		return RoundFrame{}, false, err
	}
	if current.Ordinal > 1 {
		ids, err := s.q.ListRecentSettledWorkerResultIDsBefore(ctx, db.ListRecentSettledWorkerResultIDsBeforeParams{
			WorkerID: w.ID, BeforeOrdinal: current.Ordinal, PageLimit: MaxFrameEarlierResults,
		})
		if err != nil {
			return RoundFrame{}, false, err
		}
		slices.Reverse(ids)
		frame.EarlierResults = ids
		if rev.PriorResultID != "" {
			frame.PriorChange = "open"
			if rev.PriorChange != "" {
				frame.PriorChange = rev.PriorChange
			}
		}
		frame.Workspace = WorkspaceRetained
		if rev.PrepCreatedAt > current.CreatedAt {
			frame.Workspace = WorkspaceRestarted
		}
		// A preparation made after the earlier change settled was this round's.
		if rev.PrepCreatedAt != "" && rev.PriorSettledAt != "" && rev.PrepCreatedAt > rev.PriorSettledAt {
			switch frame.PriorChange {
			case ChangeLanded, ChangeUndone:
				frame.Workspace = WorkspaceRefreshed
			case ChangeRejected:
				frame.Workspace = WorkspaceReset
			}
		}
	}
	s.frameCache.put(rev, frame)
	return frame, true, nil
}

// frameInstructionsHeaderBytes is the framing prefix rendered ahead of a round
// frame's instruction list ("Instructions:\n").
const frameInstructionsHeaderBytes = len("Instructions:\n")

// roundTask reads what a round works on: the round that completed its brief,
// zero while the brief still holds, and its instructions.
func (s *Store) roundTask(ctx context.Context, workerID, goal string, ordinal int64) (doneIn int64, kept []Message, omitted int, err error) {
	done, err := s.q.GetLatestCompleteWorkerRoundBefore(ctx, db.GetLatestCompleteWorkerRoundBeforeParams{WorkerID: workerID, BeforeOrdinal: ordinal})
	if err != nil && !db.IsNoRows(err) {
		return 0, nil, 0, err
	}
	if err == nil && goal != "" && done.Brief == goal {
		rows, err := s.q.ListCurrentWorkerInstructions(ctx, db.ListCurrentWorkerInstructionsParams{WorkerID: workerID, AfterRound: done.Ordinal, Round: ordinal})
		if err != nil {
			return 0, nil, 0, err
		}
		if kept, omitted = boundRoundInstructions(rows); len(kept) > 0 {
			return done.Ordinal, kept, omitted, nil
		}
	}
	rows, err := s.q.ListWorkerRoundOpeningMessages(ctx, db.ListWorkerRoundOpeningMessagesParams{WorkerID: workerID, Round: ordinal})
	if err != nil {
		return 0, nil, 0, err
	}
	kept, omitted = boundRoundInstructions(rows)
	return 0, kept, omitted, nil
}

// RoundRequest is what the round of jobID was asked to do: its brief, or the
// current instructions once an earlier round completed the brief.
func (s *Store) RoundRequest(ctx context.Context, jobID string) (string, bool, error) {
	round, ok, err := s.RoundByJob(ctx, jobID)
	if err != nil || !ok {
		return "", false, err
	}
	brief := strings.TrimSpace(round.Brief)
	doneIn, instructions, _, err := s.roundTask(ctx, round.WorkerID, round.Brief, round.Ordinal)
	if err != nil || doneIn == 0 {
		return brief, brief != "", err
	}
	bodies := make([]string, len(instructions))
	for i, m := range instructions {
		bodies[i] = m.Body
	}
	return strings.Join(bodies, "\n\n"), true, nil
}

// boundRoundInstructions keeps instructions within count and byte limits,
// prioritizing the newest instruction, then the first, then others from new
// to old. When a kept instruction exceeds the remaining byte budget it is cut
// at a UTF-8 rune boundary with an omitted-byte count, returning the count of
// completely omitted instructions.
func boundRoundInstructions(rows []db.WorkerMessages) ([]Message, int) {
	if len(rows) == 0 {
		return nil, 0
	}
	msgs := make([]Message, 0, len(rows))
	for _, r := range rows {
		msgs = append(msgs, messageFromRow(r))
	}
	total := len(msgs)
	if len(msgs) > MaxFrameInstructions {
		tail := msgs[len(msgs)-(MaxFrameInstructions-1):]
		msgs = append([]Message{msgs[0]}, tail...)
	}
	order := make([]int, 0, len(msgs))
	order = append(order, len(msgs)-1)
	if len(msgs) > 1 {
		order = append(order, 0)
	}
	for i := len(msgs) - 2; i >= 1; i-- {
		order = append(order, i)
	}

	budget := MaxFrameInstructionBytes
	keptByIdx := make(map[int]Message, len(msgs))
	for _, idx := range order {
		if budget <= 0 {
			break
		}
		m := msgs[idx]
		sz := messageByteLen(m)
		if sz <= budget {
			keptByIdx[idx] = m
			budget -= sz
			continue
		}
		if cut, ok := truncateMessageToBudget(m, budget); ok {
			keptByIdx[idx] = cut
			budget -= messageByteLen(cut)
		}
	}

	kept := make([]Message, 0, len(keptByIdx))
	for i := range msgs {
		if m, ok := keptByIdx[i]; ok {
			kept = append(kept, m)
		}
	}
	return kept, total - len(kept)
}

func truncateMessageToBudget(m Message, budget int) (Message, bool) {
	avail := budget - len(m.ArtifactRef)
	if avail <= 0 || len(m.Body) == 0 {
		return Message{}, false
	}
	marker := func(omitted int) string {
		return fmt.Sprintf("... (%d bytes omitted)", omitted)
	}
	minMarker := len(marker(1))
	if avail <= minMarker {
		return Message{}, false
	}
	cut := min(len(m.Body)-1, avail-minMarker)
	for cut > 0 {
		cut = clampUTF8Boundary(m.Body, cut)
		if cut == 0 {
			break
		}
		omitted := len(m.Body) - cut
		suff := marker(omitted)
		if cut+len(suff) <= avail {
			m.Body = m.Body[:cut] + suff
			return m, true
		}
		cut--
	}
	return Message{}, false
}

func clampUTF8Boundary(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	if n <= 0 {
		return 0
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

// EarlierResults lists up to MaxFrameEarlierResults handles of the settled
// rounds of the worker whose child session the actor runs in, oldest first.
func (s *Store) EarlierResults(ctx context.Context, actor Actor) ([]string, error) {
	w, err := s.Self(ctx, actor)
	if err != nil {
		return nil, err
	}
	ids, err := s.q.ListRecentSettledWorkerResultIDsBefore(ctx, db.ListRecentSettledWorkerResultIDsBeforeParams{
		WorkerID: w.ID, BeforeOrdinal: w.NextRoundOrdinal, PageLimit: MaxFrameEarlierResults,
	})
	if err != nil {
		return nil, err
	}
	slices.Reverse(ids)
	return ids, nil
}

// StartBase identifies the settled job a stacked worker's first lane starts from.
type StartBase struct {
	JobID string
}

// StartBase returns the base job recorded for workerID's start, if any.
func (s *Store) StartBase(ctx context.Context, actor Actor, workerID string) (StartBase, bool, error) {
	if err := actor.check(); err != nil {
		return StartBase{}, false, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return StartBase{}, false, err
	}
	jobID, err := s.q.GetWorkerStartBase(ctx, w.ID)
	if db.IsNoRows(err) {
		return StartBase{}, false, nil
	}
	return StartBase{JobID: jobID}, err == nil, err
}
