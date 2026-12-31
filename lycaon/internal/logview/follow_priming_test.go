package logview

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

func writeJSONLLine(t *testing.T, path string, v any, appendMode bool) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	flags := os.O_CREATE | os.O_WRONLY
	if appendMode {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestAttachFollowEmitsFirstPostAttachRecordWithoutReemittingBacklog(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	sessPath := filepath.Join(dir, "sessions.jsonl")

	baseTS := time.Now().Add(-time.Minute).UTC()
	writeJSONLLine(t, sessPath, SessionRecord{TS: baseTS, SessionID: "s1", AgentType: "coordinator", Task: "old task"}, false)
	writeJSONLLine(t, llmPath, LLMRecord{
		TS: baseTS, SessionID: "s1", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{
			{ID: "u1", Role: "user", TS: baseTS, Content: rawStr(t, "historical prompt")},
			{ID: "a1", Role: "assistant", TS: baseTS, Content: rawStr(t, "historical reasoning")},
		},
	}, false)

	eng, llmTail, sessTail := AttachFollow(llmPath, sessPath, DefaultPrimeBytes)

	// Nothing appended yet -> zero events.
	if recs, err := sessTail.Poll(); err != nil || len(eng.SessionEvents(recs)) != 0 {
		t.Fatalf("unexpected pre-attach session events: %v %v", recs, err)
	}
	if recs, err := llmTail.Poll(); err != nil || len(eng.LLMEvents(recs)) != 0 {
		t.Fatalf("unexpected pre-attach llm events: %v %v", recs, err)
	}

	// First post-attach cumulative snapshot for s1 repeats historical IDs and adds new ID a2.
	now := time.Now().UTC()
	writeJSONLLine(t, llmPath, LLMRecord{
		TS: now, SessionID: "s1", AgentType: "coordinator", Iteration: 2,
		Messages: []LLMMessage{
			{ID: "u1", Role: "user", TS: baseTS, Content: rawStr(t, "historical prompt")},
			{ID: "a1", Role: "assistant", TS: baseTS, Content: rawStr(t, "historical reasoning")},
			{ID: "a2", Role: "assistant", TS: now, Content: rawStr(t, "fresh post-attach answer")},
		},
	}, true)

	recs, err := llmTail.Poll()
	if err != nil {
		t.Fatalf("poll llm: %v", err)
	}
	evs := eng.LLMEvents(recs)
	if len(evs) != 1 || evs[0].MsgID != "a2" || evs[0].Kind != EventSay {
		t.Fatalf("expected only new post-attach message a2, got %+v", evs)
	}
}

func TestAttachFollowNewSessionAndReversedArrival(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	sessPath := filepath.Join(dir, "sessions.jsonl")

	// Existing pre-attach session s1.
	writeJSONLLine(t, llmPath, LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{{ID: "old-1", Role: "assistant", Content: rawStr(t, "before")}},
	}, false)

	eng, llmTail, sessTail := AttachFollow(llmPath, sessPath, DefaultPrimeBytes)

	// Reversed arrival: new session s2's LLMRecord arrives BEFORE its SessionRecord.
	writeJSONLLine(t, llmPath, LLMRecord{
		SessionID: "s2", AgentType: "worker", Iteration: 1,
		Messages: []LLMMessage{
			{ID: "s2-m1", Role: "assistant", Content: rawStr(t, "first turn of new worker")},
			{ID: "", Role: "assistant", Content: rawStr(t, "missing-id message still emits")},
		},
	}, true)

	llmRecs, err := llmTail.Poll()
	if err != nil {
		t.Fatalf("poll llm: %v", err)
	}
	evs := eng.LLMEvents(llmRecs)
	if len(evs) != 2 || evs[0].MsgID != "s2-m1" || evs[1].Summary != "missing-id message still emits" {
		t.Fatalf("expected first turn of new session + missing-ID message, got %+v", evs)
	}

	// SessionRecord for s2 arrives AFTER its first LLMRecord -> spawn event still emits.
	writeJSONLLine(t, sessPath, SessionRecord{
		SessionID: "s2", ParentSessionID: "s1", AgentType: "worker", Task: "inspect",
	}, true)
	sessRecs, err := sessTail.Poll()
	if err != nil {
		t.Fatalf("poll sessions: %v", err)
	}
	sessEvs := eng.SessionEvents(sessRecs)
	if len(sessEvs) != 1 || sessEvs[0].Kind != EventSpawn || sessEvs[0].SessionID != "s2" {
		t.Fatalf("expected delayed spawn event for s2, got %+v", sessEvs)
	}
}

func TestAttachFollowPartialLastLineAtAttachment(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	sessPath := filepath.Join(dir, "sessions.jsonl")

	// Write one complete historical line plus the first half of a second line (no trailing newline).
	writeJSONLLine(t, llmPath, LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{{ID: "m-old", Role: "assistant", Content: rawStr(t, "old")}},
	}, false)

	inFlight := LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 2,
		Messages: []LLMMessage{
			{ID: "m-old", Role: "assistant", Content: rawStr(t, "old")},
			{ID: "m-split", Role: "assistant", Content: rawStr(t, "completed after attach")},
		},
	}
	raw, err := json.Marshal(inFlight)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	split := len(raw) / 2
	f, err := os.OpenFile(llmPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.Write(raw[:split]); err != nil {
		t.Fatalf("write prefix: %v", err)
	}
	_ = f.Close()

	// Attach while the second line is still half-written.
	eng, llmTail, _ := AttachFollow(llmPath, sessPath, DefaultPrimeBytes)

	// Poll before the line finishes -> zero events.
	if recs, err := llmTail.Poll(); err != nil || len(recs) != 0 {
		t.Fatalf("expected 0 records while line is incomplete, got %d %v", len(recs), err)
	}

	// Complete the line with the remaining bytes + newline.
	f, err = os.OpenFile(llmPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.Write(append(raw[split:], '\n')); err != nil {
		t.Fatalf("write suffix: %v", err)
	}
	_ = f.Close()

	recs, err := llmTail.Poll()
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	evs := eng.LLMEvents(recs)
	if len(evs) != 1 || evs[0].MsgID != "m-split" {
		t.Fatalf("expected completed partial line m-split without re-emitting m-old, got %+v", evs)
	}
}

func TestTailerDetectsEqualAndLargerPathReplacementWithoutWipingHistory(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	sessPath := filepath.Join(dir, "sessions.jsonl")

	rec1 := LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{{ID: "s1-old", Role: "assistant", Content: rawStr(t, "alpha-1111")}},
	}
	rec2 := LLMRecord{
		SessionID: "s2", AgentType: "worker", Iteration: 1,
		Messages: []LLMMessage{{ID: "s2-old", Role: "assistant", Content: rawStr(t, "bravo-2222")}},
	}
	writeJSONLLine(t, llmPath, rec1, false)
	writeJSONLLine(t, llmPath, rec2, true)

	eng, llmTail, _ := AttachFollow(llmPath, sessPath, DefaultPrimeBytes)
	origInfo, err := os.Stat(llmPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	// Replace path with a brand-new file of EQUAL size (same byte length, new inode)
	// containing s2's historical message (must NOT re-emit) and a new s1 message (MUST emit).
	tmpEqual := filepath.Join(dir, "llm-equal.tmp")
	equalRec1 := LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 2,
		Messages: []LLMMessage{{ID: "s1-new", Role: "assistant", Content: rawStr(t, "alpha-1111")}},
	}
	writeJSONLLine(t, tmpEqual, equalRec1, false)
	writeJSONLLine(t, tmpEqual, rec2, true)
	eqInfo, err := os.Stat(tmpEqual)
	if err != nil {
		t.Fatalf("stat equal: %v", err)
	}
	if eqInfo.Size() != origInfo.Size() {
		t.Fatalf("test setup expected equal size: got %d want %d", eqInfo.Size(), origInfo.Size())
	}
	if err := os.Rename(tmpEqual, llmPath); err != nil {
		t.Fatalf("rename equal: %v", err)
	}

	recs, rotated, err := llmTail.PollWithStatus()
	if err != nil {
		t.Fatalf("poll equal replacement: %v", err)
	}
	if !rotated {
		t.Fatalf("expected equal-size path replacement to be detected as rotated")
	}
	evs := eng.LLMEvents(recs)
	if len(evs) != 1 || evs[0].MsgID != "s1-new" {
		t.Fatalf("expected only s1-new after equal replacement (preserving s2-old history), got %+v", evs)
	}

	// Replace path with a LARGER file containing cumulative snapshots (repeating s1-old, s1-new, s2-old)
	// plus one new message s2-new. Only s2-new may emit.
	tmpLarger := filepath.Join(dir, "llm-larger.tmp")
	writeJSONLLine(t, tmpLarger, LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 2,
		Messages: []LLMMessage{
			{ID: "s1-old", Role: "assistant", Content: rawStr(t, "alpha-1111")},
			{ID: "s1-new", Role: "assistant", Content: rawStr(t, "alpha-1111")},
		},
	}, false)
	writeJSONLLine(t, tmpLarger, LLMRecord{
		SessionID: "s2", AgentType: "worker", Iteration: 2,
		Messages: []LLMMessage{
			{ID: "s2-old", Role: "assistant", Content: rawStr(t, "bravo-2222")},
			{ID: "s2-new", Role: "assistant", Content: rawStr(t, "larger replacement genuinely new message")},
		},
	}, true)
	largerInfo, err := os.Stat(tmpLarger)
	if err != nil || largerInfo.Size() <= eqInfo.Size() {
		t.Fatalf("test setup expected larger replacement file: %v", err)
	}
	if err := os.Rename(tmpLarger, llmPath); err != nil {
		t.Fatalf("rename larger: %v", err)
	}

	recs, rotated, err = llmTail.PollWithStatus()
	if err != nil {
		t.Fatalf("poll larger replacement: %v", err)
	}
	if !rotated {
		t.Fatalf("expected larger-size path replacement to be detected as rotated")
	}
	evs = eng.LLMEvents(recs)
	if len(evs) != 1 || evs[0].MsgID != "s2-new" {
		t.Fatalf("expected only s2-new after larger replacement without re-emitting history, got %+v", evs)
	}
}

func TestAttachFollowBoundedCapFallback(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	sessPath := filepath.Join(dir, "sessions.jsonl")

	oldTS := time.Now().Add(-5 * time.Minute).UTC()
	// Dormant session s-old falls before a tiny maxPrimeBytes window.
	writeJSONLLine(t, llmPath, LLMRecord{
		TS: oldTS, SessionID: "s-old", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{{ID: "d-old", Role: "assistant", TS: oldTS, Content: rawStr(t, "dormant history")}},
	}, false)
	// Padding records push s-old beyond the 256-byte prime window.
	for i := 0; i < 6; i++ {
		writeJSONLLine(t, llmPath, LLMRecord{
			TS: oldTS, SessionID: "s-pad", AgentType: "worker", Iteration: i + 1,
			Messages: []LLMMessage{{ID: "pad-" + string(rune('a'+i)), Role: "assistant", TS: oldTS, Content: rawStr(t, "padding payload to exceed bounded cap")}},
		}, true)
	}

	eng, llmTail, _ := AttachFollow(llmPath, sessPath, 256)
	if eng.primedComplete {
		t.Fatalf("expected bounded prime cap to mark primedComplete=false")
	}

	// Dormant s-old wakes up after attach with historical timestamped message,
	// an untimestamped message (conservatively baselined under cap fallback),
	// and a post-attach timestamped message (emits immediately).
	postTS := time.Now().Add(time.Second).UTC()
	writeJSONLLine(t, llmPath, LLMRecord{
		TS: postTS, SessionID: "s-old", AgentType: "coordinator", Iteration: 2,
		Messages: []LLMMessage{
			{ID: "d-old", Role: "assistant", TS: oldTS, Content: rawStr(t, "dormant history")},
			{ID: "d-notime", Role: "assistant", Content: rawStr(t, "untimestamped fallback")},
			{ID: "d-new", Role: "assistant", TS: postTS, Content: rawStr(t, "fresh post-attach under cap")},
		},
	}, true)

	recs, err := llmTail.Poll()
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	evs := eng.LLMEvents(recs)
	if len(evs) != 1 || evs[0].MsgID != "d-new" {
		t.Fatalf("expected only post-attach timestamped d-new under cap fallback, got %+v", evs)
	}
}

func TestBoundedAttachWorkAndZeroIdleReadsOnUnfinishedLine(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")

	// Write an earlier completed record that must NOT be replayed when the later
	// oversized unfinished line finishes after attachment.
	older := LLMRecord{
		SessionID: "s0", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{{ID: "m-older", Role: "assistant", Content: rawStr(t, "earlier completed record")}},
	}
	writeJSONLLine(t, llmPath, older, false)

	// Append one huge unfinished line (no trailing newline) exceeding the small 128-byte limit.
	rec := LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{{
			ID:      "m-big",
			Role:    "assistant",
			Content: rawStr(t, string(make([]byte, 900))),
		}},
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for i := range raw {
		if raw[i] == 0 {
			raw[i] = 'x'
		}
	}
	f, err := os.OpenFile(llmPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open unfinished: %v", err)
	}
	if _, err := f.Write(raw); err != nil {
		t.Fatalf("write unfinished: %v", err)
	}
	_ = f.Close()

	const limit int64 = 128
	tailer, primed, complete, err := NewPrimedTailer[LLMRecord](llmPath, limit)
	if err != nil {
		t.Fatalf("NewPrimedTailer: %v", err)
	}
	if complete || len(primed) != 0 {
		t.Fatalf("expected incomplete empty prime on oversized unfinished line, got complete=%v primed=%d", complete, len(primed))
	}
	if tailer.bytesRead > limit+1 {
		t.Fatalf("attach read %d bytes, exceeding bounded limit %d+1", tailer.bytesRead, limit)
	}

	// Repeated idle polls while the unfinished line is unchanged must read 0 additional bytes.
	readsAfterAttach := tailer.bytesRead
	for i := 0; i < 5; i++ {
		recs, rotated, err := tailer.PollWithStatus()
		if err != nil || rotated || len(recs) != 0 {
			t.Fatalf("idle poll %d: recs=%d rotated=%v err=%v", i, len(recs), rotated, err)
		}
	}
	if tailer.bytesRead != readsAfterAttach {
		t.Fatalf("idle polls re-read %d bytes on unchanged unfinished line; want 0", tailer.bytesRead-readsAfterAttach)
	}

	// Complete the SAME oversized line alongside a subsequent valid record.
	nextRec := LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 2,
		Messages: []LLMMessage{{ID: "m-next", Role: "assistant", Content: rawStr(t, "following valid record")}},
	}
	nextRaw, err := json.Marshal(nextRec)
	if err != nil {
		t.Fatalf("marshal next: %v", err)
	}
	f, err = os.OpenFile(llmPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open complete: %v", err)
	}
	if _, err := f.Write(append([]byte{'\n'}, append(nextRaw, '\n')...)); err != nil {
		t.Fatalf("write complete: %v", err)
	}
	_ = f.Close()

	recs, rotated, err := tailer.PollWithStatus()
	if err != nil || rotated {
		t.Fatalf("poll after completing oversized line: rotated=%v err=%v", rotated, err)
	}
	if len(recs) != 2 || recs[0].Messages[0].ID != "m-big" || recs[1].Messages[0].ID != "m-next" {
		t.Fatalf("expected [m-big, m-next] without replaying m-older, got %+v", recs)
	}
	// Subsequent poll must not replay either record.
	if again, _, err := tailer.PollWithStatus(); err != nil || len(again) != 0 {
		t.Fatalf("expected 0 records on repeat poll, got %d err=%v", len(again), err)
	}
}

func TestPrimeRefusesEqualSizeReplacementAndTruncationBetweenConstructionAndPrime(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")

	origRec := LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{{ID: "orig-1", Role: "assistant", Content: rawStr(t, "payload-aaaa")}},
	}
	writeJSONLLine(t, llmPath, origRec, false)
	origInfo, err := os.Stat(llmPath)
	if err != nil {
		t.Fatalf("stat orig: %v", err)
	}

	tailer := NewTailer[LLMRecord](llmPath, false)

	// Equal-size replacement BEFORE Prime is called.
	tmpPath := filepath.Join(dir, "llm-repl.tmp")
	replRec := LLMRecord{
		SessionID: "s1", AgentType: "coordinator", Iteration: 1,
		Messages: []LLMMessage{{ID: "repl-1", Role: "assistant", Content: rawStr(t, "payload-bbbb")}},
	}
	writeJSONLLine(t, tmpPath, replRec, false)
	replInfo, err := os.Stat(tmpPath)
	if err != nil || replInfo.Size() != origInfo.Size() {
		t.Fatalf("expected equal-size replacement setup: got %d want %d err=%v", replInfo.Size(), origInfo.Size(), err)
	}
	if err := os.Rename(tmpPath, llmPath); err != nil {
		t.Fatalf("rename: %v", err)
	}

	primed, complete, err := tailer.Prime(DefaultPrimeBytes)
	if err != nil {
		t.Fatalf("Prime after replacement: %v", err)
	}
	if complete || len(primed) != 0 {
		t.Fatalf("Prime must not seed from replaced file or claim completeScan: complete=%v primed=%d", complete, len(primed))
	}

	// Poll detects replacement and emits repl-1 (not suppressed by Prime).
	eng := NewFollowEngine()
	eng.PrimeLLM(primed, true, time.Now())
	recs, rotated, err := tailer.PollWithStatus()
	if err != nil || !rotated {
		t.Fatalf("Poll after replacement: rotated=%v err=%v", rotated, err)
	}
	evs := eng.LLMEvents(recs)
	if len(evs) != 1 || evs[0].MsgID != "repl-1" {
		t.Fatalf("expected repl-1 to emit after replacement, got %+v", evs)
	}

	// Truncation between NewTailer and Prime must also return complete=false and empty primed.
	truncTailer := NewTailer[LLMRecord](llmPath, false)
	if err := os.Truncate(llmPath, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	truncPrimed, truncComplete, err := truncTailer.Prime(DefaultPrimeBytes)
	if err != nil || truncComplete || len(truncPrimed) != 0 {
		t.Fatalf("Prime after truncation: primed=%d complete=%v err=%v", len(truncPrimed), truncComplete, err)
	}
}

func TestAlignedVsSplitCapBoundaryRetainsExactRecordAndNoReplay(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	sessPath := filepath.Join(dir, "sessions.jsonl")

	r1 := LLMRecord{SessionID: "s1", AgentType: "coordinator", Iteration: 1, Messages: []LLMMessage{{ID: "m1", Role: "assistant", Content: rawStr(t, "first-record-aaaa")}}}
	r2 := LLMRecord{SessionID: "s1", AgentType: "coordinator", Iteration: 2, Messages: []LLMMessage{{ID: "m2", Role: "assistant", Content: rawStr(t, "second-record-bbb")}}}
	r3 := LLMRecord{SessionID: "s1", AgentType: "coordinator", Iteration: 3, Messages: []LLMMessage{{ID: "m3", Role: "assistant", Content: rawStr(t, "third-record-cccc")}}}

	b1, _ := json.Marshal(r1)
	b2, _ := json.Marshal(r2)
	b3, _ := json.Marshal(r3)
	l1 := int64(len(b1) + 1)
	l2 := int64(len(b2) + 1)
	l3 := int64(len(b3) + 1)

	writeJSONLLine(t, llmPath, r1, false)
	writeJSONLLine(t, llmPath, r2, true)
	writeJSONLLine(t, llmPath, r3, true)

	// Aligned cap: windowStart == l1 (preceded by exact '\n'). Both r2 and r3 MUST be retained.
	alignedCap := l2 + l3
	if alignedCap >= l1+l2+l3 {
		t.Fatalf("invalid aligned cap setup")
	}
	engAligned, alignedTail, _ := AttachFollow(llmPath, sessPath, alignedCap)
	if engAligned.primedComplete {
		t.Fatalf("expected aligned cap < file size to report primedComplete=false")
	}
	if !engAligned.seenMsg["m2"] || !engAligned.seenMsg["m3"] {
		t.Fatalf("aligned cap must retain both m2 and m3; seen=%+v", engAligned.seenMsg)
	}
	if engAligned.seenMsg["m1"] {
		t.Fatalf("aligned cap should not include m1 before cap; seen=%+v", engAligned.seenMsg)
	}

	// Split cap: windowStart lands mid-r2 (byte before windowStart != '\n'). r2 dropped, r3 retained.
	splitCap := l2/2 + l3
	engSplit, _, _ := AttachFollow(llmPath, sessPath, splitCap)
	if engSplit.primedComplete {
		t.Fatalf("expected split cap to report primedComplete=false")
	}
	if engSplit.seenMsg["m2"] {
		t.Fatalf("split cap starting mid-r2 must drop partial r2; seen=%+v", engSplit.seenMsg)
	}
	if !engSplit.seenMsg["m3"] {
		t.Fatalf("split cap must retain complete r3; seen=%+v", engSplit.seenMsg)
	}

	// Post-attach cumulative snapshot repeats m1 (outside aligned cap), m2, m3, and adds m4:
	// aligned engine emits ONLY post-attach timestamped m4.
	oldTS := time.Now().Add(-5 * time.Minute).UTC()
	postTS := time.Now().Add(time.Second).UTC()
	writeJSONLLine(t, llmPath, LLMRecord{
		TS: postTS, SessionID: "s1", AgentType: "coordinator", Iteration: 4,
		Messages: []LLMMessage{
			{ID: "m1", Role: "assistant", TS: oldTS, Content: rawStr(t, "first-record-aaaa")},
			{ID: "m2", Role: "assistant", TS: oldTS, Content: rawStr(t, "second-record-bbb")},
			{ID: "m3", Role: "assistant", TS: oldTS, Content: rawStr(t, "third-record-cccc")},
			{ID: "m4", Role: "assistant", TS: postTS, Content: rawStr(t, "fourth-post-attach")},
		},
	}, true)
	recs, err := alignedTail.Poll()
	if err != nil {
		t.Fatalf("poll aligned: %v", err)
	}
	evs := engAligned.LLMEvents(recs)
	if len(evs) != 1 || evs[0].MsgID != "m4" {
		t.Fatalf("expected only m4 without replaying m2 or m3, got %+v", evs)
	}
}

func TestAttachFollowReadsCreatedAtFromRealCaptureWriterUnderBoundedCap(t *testing.T) {
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	sessPath := filepath.Join(dir, "sessions.jsonl")

	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", llmPath)
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	oldTS := time.Now().Add(-5 * time.Minute).UTC()
	// Dormant session s-old written by the real capture writer (serializing created_at).
	observability.LogLLMRequest("local", "model", "stream", []api.Message{
		{ID: "real-old-1", Role: api.MessageRoleAssistant, Content: "dormant history from real writer", CreatedAt: oldTS},
	}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
		SessionID: "s-old", AgentType: "coordinator", Iteration: 1,
	}, nil, "")

	// Padding records from the real writer push s-old outside the bounded prime window.
	for i := 0; i < 6; i++ {
		observability.LogLLMRequest("local", "model", "stream", []api.Message{
			{ID: "pad-" + string(rune('a'+i)), Role: api.MessageRoleAssistant, Content: "padding payload to exceed bounded prime cap", CreatedAt: oldTS},
		}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
			SessionID: "s-pad", AgentType: "worker", Iteration: i + 1,
		}, nil, "")
	}

	eng, llmTail, _ := AttachFollow(llmPath, sessPath, 256)
	if eng.primedComplete {
		t.Fatalf("expected bounded prime cap to mark primedComplete=false")
	}

	postTS := time.Now().Add(time.Second).UTC()
	observability.LogLLMRequest("local", "model", "stream", []api.Message{
		{ID: "real-old-1", Role: api.MessageRoleAssistant, Content: "dormant history from real writer", CreatedAt: oldTS},
		{ID: "real-new-2", Role: api.MessageRoleAssistant, Content: "fresh post-attach message from real writer", CreatedAt: postTS},
	}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
		SessionID: "s-old", AgentType: "coordinator", Iteration: 2,
	}, nil, "")

	recs, err := llmTail.Poll()
	if err != nil {
		t.Fatalf("poll real writer record: %v", err)
	}
	evs := eng.LLMEvents(recs)
	if len(evs) != 1 || evs[0].MsgID != "real-new-2" {
		t.Fatalf("expected real-writer created_at post-attach message real-new-2 to emit without replaying real-old-1, got %+v", evs)
	}

	// Legacy ts-only JSONL records must still be accepted alongside created_at.
	legacyTS := time.Now().Add(2 * time.Second).UTC()
	writeJSONLLine(t, llmPath, LLMRecord{
		TS: legacyTS, SessionID: "s-legacy", AgentType: "worker", Iteration: 2,
		Messages: []LLMMessage{
			{ID: "legacy-old", Role: "assistant", TS: oldTS, Content: rawStr(t, "legacy old")},
			{ID: "legacy-new", Role: "assistant", TS: legacyTS, Content: rawStr(t, "legacy new")},
		},
	}, true)
	legacyRecs, err := llmTail.Poll()
	if err != nil {
		t.Fatalf("poll legacy ts record: %v", err)
	}
	legacyEvs := eng.LLMEvents(legacyRecs)
	if len(legacyEvs) != 1 || legacyEvs[0].MsgID != "legacy-new" {
		t.Fatalf("expected legacy ts post-attach message legacy-new only, got %+v", legacyEvs)
	}
}

func TestAttachFollowPartialHistoryTracksPerMessageAndUsesMessageTime(t *testing.T) {
	t.Run("iteration_1_does_not_leak_pre_attach_messages", func(t *testing.T) {
		dir := t.TempDir()
		llmPath := filepath.Join(dir, "llm-requests.jsonl")
		sessPath := filepath.Join(dir, "sessions.jsonl")

		t.Setenv("LYCAON_LLM_DEBUG", "1")
		t.Setenv("LYCAON_LLM_DEBUG_FILE", llmPath)
		observability.CloseLLMDebug()
		t.Cleanup(observability.CloseLLMDebug)

		oldTS := time.Now().Add(-5 * time.Minute).UTC()
		for i := 0; i < 6; i++ {
			observability.LogLLMRequest("local", "model", "stream", []api.Message{
				{ID: "pad-" + string(rune('a'+i)), Role: api.MessageRoleAssistant, Content: "padding payload to force partial prime history", CreatedAt: oldTS},
			}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
				SessionID: "s-pad", AgentType: "worker", Iteration: i + 1,
			}, nil, "")
		}

		eng, llmTail, _ := AttachFollow(llmPath, sessPath, 256)
		if eng.primedComplete {
			t.Fatalf("expected partial prime history (primedComplete=false)")
		}

		postTS := time.Now().Add(time.Second).UTC()
		// An iteration-1 post-attach record carrying both an old pre-attach message and a new message.
		observability.LogLLMRequest("local", "model", "stream", []api.Message{
			{ID: "iter1-old", Role: api.MessageRoleUser, Content: "historical prompt from before attach", CreatedAt: oldTS},
			{ID: "iter1-new", Role: api.MessageRoleAssistant, Content: "fresh post-attach response at iter 1", CreatedAt: postTS},
		}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
			SessionID: "s-iter1", AgentType: "coordinator", Iteration: 1,
		}, nil, "")

		recs, err := llmTail.Poll()
		if err != nil {
			t.Fatalf("poll iter1: %v", err)
		}
		evs := eng.LLMEvents(recs)
		if len(evs) != 1 || evs[0].MsgID != "iter1-new" {
			t.Fatalf("iteration 1 under partial history must emit only iter1-new and suppress iter1-old, got %+v", evs)
		}
	})

	t.Run("seen_session_does_not_leak_unprimed_old_messages", func(t *testing.T) {
		dir := t.TempDir()
		llmPath := filepath.Join(dir, "llm-requests.jsonl")
		sessPath := filepath.Join(dir, "sessions.jsonl")

		t.Setenv("LYCAON_LLM_DEBUG", "1")
		t.Setenv("LYCAON_LLM_DEBUG_FILE", llmPath)
		observability.CloseLLMDebug()
		t.Cleanup(observability.CloseLLMDebug)

		oldTS := time.Now().Add(-5 * time.Minute).UTC()
		// Earlier pre-attach message for s-seen falls BEFORE the prime window.
		observability.LogLLMRequest("local", "model", "stream", []api.Message{
			{ID: "seen-older-1", Role: api.MessageRoleUser, Content: "older message outside prime window", CreatedAt: oldTS},
		}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
			SessionID: "s-seen", AgentType: "coordinator", Iteration: 1,
		}, nil, "")

		// Padding pushes seen-older-1 outside the prime cap.
		for i := 0; i < 6; i++ {
			observability.LogLLMRequest("local", "model", "stream", []api.Message{
				{ID: "pad-" + string(rune('a'+i)), Role: api.MessageRoleAssistant, Content: "padding payload to separate older and newer records", CreatedAt: oldTS},
			}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
				SessionID: "s-pad", AgentType: "worker", Iteration: i + 1,
			}, nil, "")
		}

		// Later pre-attach record for the SAME session s-seen IS inside the prime window
		// (only carrying seen-window-2, not seen-older-1).
		observability.LogLLMRequest("local", "model", "stream", []api.Message{
			{ID: "seen-window-2", Role: api.MessageRoleAssistant, Content: "in-window message", CreatedAt: oldTS},
		}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
			SessionID: "s-seen", AgentType: "coordinator", Iteration: 2,
		}, nil, "")

		eng, llmTail, _ := AttachFollow(llmPath, sessPath, 600)
		if eng.primedComplete {
			t.Fatalf("expected partial prime history (primedComplete=false)")
		}
		if !eng.seenMsg["seen-window-2"] {
			t.Fatalf("expected seen-window-2 to be inside prime window; seen=%+v", eng.seenMsg)
		}
		if eng.seenMsg["seen-older-1"] {
			t.Fatalf("expected seen-older-1 to fall outside prime window; seen=%+v", eng.seenMsg)
		}

		// Post-attach snapshot for s-seen includes seen-older-1 (unprimed old), seen-window-2 (primed), and seen-fresh-3 (new).
		postTS := time.Now().Add(time.Second).UTC()
		observability.LogLLMRequest("local", "model", "stream", []api.Message{
			{ID: "seen-older-1", Role: api.MessageRoleUser, Content: "older message outside prime window", CreatedAt: oldTS},
			{ID: "seen-window-2", Role: api.MessageRoleAssistant, Content: "in-window message", CreatedAt: oldTS},
			{ID: "seen-fresh-3", Role: api.MessageRoleAssistant, Content: "fresh post-attach message", CreatedAt: postTS},
		}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
			SessionID: "s-seen", AgentType: "coordinator", Iteration: 3,
		}, nil, "")

		recs, err := llmTail.Poll()
		if err != nil {
			t.Fatalf("poll seen session: %v", err)
		}
		evs := eng.LLMEvents(recs)
		if len(evs) != 1 || evs[0].MsgID != "seen-fresh-3" {
			t.Fatalf("seen session under partial history must emit only seen-fresh-3 and suppress unprimed seen-older-1, got %+v", evs)
		}
	})
}
