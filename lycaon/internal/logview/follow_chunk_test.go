package logview

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeChunkFile(t *testing.T, path, content string, appendMode bool) {
	t.Helper()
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
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestTailerPollChunkBoundsRecordsAndBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llm-requests.jsonl")
	for i := 1; i <= 5; i++ {
		writeChunkFile(t, path, fmt.Sprintf(`{"session_id":"s%d","agent_type":"coordinator"}`+"\n", i), true)
	}
	tail := NewTailer[LLMRecord](path, true)

	var got []string
	chunks := 0
	for {
		recs, st, err := tail.PollChunk(DefaultFollowChunkBytes, 2)
		if err != nil {
			t.Fatalf("PollChunk: %v", err)
		}
		if len(recs) > 2 {
			t.Fatalf("chunk returned %d records, exceeds maxRecords=2", len(recs))
		}
		for _, r := range recs {
			got = append(got, r.SessionID)
		}
		chunks++
		if !st.More {
			break
		}
	}
	if chunks < 3 {
		t.Fatalf("expected at least 3 chunks for 5 records at maxRecords=2, got %d", chunks)
	}
	if strings.Join(got, ",") != "s1,s2,s3,s4,s5" {
		t.Fatalf("got sessions %v, want [s1 s2 s3 s4 s5]", got)
	}
}

func TestTailerPollChunkOversizedBoundarySplitAndRotationDuringDiscard(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "llm-requests.jsonl")
	tail := NewTailer[LLMRecord](path, true)
	const lineCap = 128
	tail.SetMaxLineBytes(lineCap)

	// 1. Exact boundary line (len == lineCap excluding '\n') must be accepted without data loss.
	prefix := `{"session_id":"exact","agent_type":"`
	suffix := `"}`
	pad := strings.Repeat("a", lineCap-len(prefix)-len(suffix))
	exactLine := prefix + pad + suffix
	if len(exactLine) != lineCap {
		t.Fatalf("exactLine len = %d, want %d", len(exactLine), lineCap)
	}
	writeChunkFile(t, path, exactLine+"\n", false)
	recs, st, err := tail.PollChunk(4096, 10)
	if err != nil || st.More || len(recs) != 1 || recs[0].SessionID != "exact" {
		t.Fatalf("exact boundary line failed: recs=%+v st=%+v err=%v", recs, st, err)
	}

	// 2. Oversized line (len == lineCap + 1) split across two polls before '\n',
	// followed by a valid line: oversized bytes discarded, subsequent valid line decoded.
	oversizedHead := `{"session_id":"too-big","agent_type":"` + strings.Repeat("x", lineCap)
	writeChunkFile(t, path, oversizedHead, true)
	recs, st, err = tail.PollChunk(4096, 10)
	if err != nil || len(recs) != 0 {
		t.Fatalf("oversized partial head: recs=%+v st=%+v err=%v", recs, st, err)
	}
	// Finish oversized line and append a valid line.
	writeChunkFile(t, path, `"}`+"\n"+`{"session_id":"after-oversized","agent_type":"coordinator"}`+"\n", true)
	recs, st, err = tail.PollChunk(4096, 10)
	if err != nil || st.More || len(recs) != 1 || recs[0].SessionID != "after-oversized" {
		t.Fatalf("after oversized discard: recs=%+v st=%+v err=%v", recs, st, err)
	}

	// 3. Rotation (atomic rename) while mid-oversized-discard must reset cleanly and decode new file.
	writeChunkFile(t, path, strings.Repeat("z", lineCap+20), true)
	recs, _, err = tail.PollChunk(4096, 10)
	if err != nil || len(recs) != 0 {
		t.Fatalf("pre-rotation oversized head: recs=%+v err=%v", recs, err)
	}
	rotated := filepath.Join(dir, "llm-requests.jsonl.new")
	writeChunkFile(t, rotated, `{"session_id":"rotated-ok","agent_type":"coordinator"}`+"\n", false)
	if err := os.Rename(rotated, path); err != nil {
		t.Fatalf("rename rotated file: %v", err)
	}
	recs, st, err = tail.PollChunk(4096, 10)
	if err != nil || !st.Reset || len(recs) != 1 || recs[0].SessionID != "rotated-ok" {
		t.Fatalf("rotation during oversized discard failed: recs=%+v st=%+v err=%v", recs, st, err)
	}
}

func TestTailerPollChunkHardByteAccountingTinyBudgetsAndIncrementalState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "llm-requests.jsonl")
	const tinyBudget int64 = 7
	const lineCap = 64

	validLine := `{"session_id":"span-budget","agent_type":"coordinator"}` + "\n"
	oversizedLine := `{"session_id":"too-big","agent_type":"` + strings.Repeat("x", lineCap) + `"}` + "\n"
	afterLine := `{"session_id":"after-big","agent_type":"worker"}` + "\n"
	writeChunkFile(t, path, validLine+oversizedLine+afterLine, false)

	tail := NewTailer[LLMRecord](path, true)
	tail.SetMaxLineBytes(lineCap)

	var (
		got        []string
		prevOffset int64
		calls      int
	)
	for {
		recs, st, err := tail.PollChunk(tinyBudget, 10)
		if err != nil {
			t.Fatalf("PollChunk call %d: %v", calls, err)
		}
		calls++
		if st.BytesRead > tinyBudget {
			t.Fatalf("call %d read %d bytes, exceeds hard budget %d", calls, st.BytesRead, tinyBudget)
		}
		if st.Offset < prevOffset {
			t.Fatalf("call %d offset regressed from %d to %d (re-read from 0)", calls, prevOffset, st.Offset)
		}
		if st.Offset-prevOffset != st.BytesRead {
			t.Fatalf("call %d offset delta %d != BytesRead %d", calls, st.Offset-prevOffset, st.BytesRead)
		}
		if len(tail.pendingLine) > lineCap+1 {
			t.Fatalf("call %d pendingLine len %d exceeded lineCap+1 (%d)", calls, len(tail.pendingLine), lineCap+1)
		}
		prevOffset = st.Offset
		for _, r := range recs {
			got = append(got, r.SessionID)
		}
		if !st.More {
			break
		}
	}
	if calls < 10 {
		t.Fatalf("expected many tiny-budget chunks, got only %d", calls)
	}
	if strings.Join(got, ",") != "span-budget,after-big" {
		t.Fatalf("got sessions %v, want [span-budget after-big]", got)
	}

	// Rotation mid-pendingLine must clear incremental buffer and decode new file cleanly.
	writeChunkFile(t, path, `{"session_id":"half-written"`, true)
	recs, st, err := tail.PollChunk(tinyBudget, 10)
	if err != nil || len(recs) != 0 || st.BytesRead > tinyBudget || len(tail.pendingLine) == 0 {
		t.Fatalf("expected buffered partial line: recs=%+v st=%+v pending=%d err=%v", recs, st, len(tail.pendingLine), err)
	}
	rotated := filepath.Join(dir, "llm-requests.jsonl.rot")
	writeChunkFile(t, rotated, `{"session_id":"fresh-after-rot","agent_type":"coordinator"}`+"\n", false)
	if err := os.Rename(rotated, path); err != nil {
		t.Fatalf("rename rotated: %v", err)
	}
	recs, st, err = tail.PollChunk(4096, 10)
	if err != nil || !st.Reset || len(recs) != 1 || recs[0].SessionID != "fresh-after-rot" || len(tail.pendingLine) != 0 {
		t.Fatalf("rotation mid-pendingLine failed: recs=%+v st=%+v pending=%d err=%v", recs, st, len(tail.pendingLine), err)
	}
}
