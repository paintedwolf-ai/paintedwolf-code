package logview

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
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
