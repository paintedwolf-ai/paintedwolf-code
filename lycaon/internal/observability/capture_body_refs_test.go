package observability

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/debugretention"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const captureBodyMarkerPrefix = "[capture-body "

// parseCaptureField classifies a captured message body as a full annotated body,
// a reference to an earlier body, or a short/unannotated body.
func parseCaptureField(t *testing.T, field string) (isRef bool, digest string, fullBody string) {
	t.Helper()
	if strings.HasPrefix(field, captureBodyMarkerPrefix) && strings.HasSuffix(field, "]") {
		rest := strings.TrimPrefix(field, captureBodyMarkerPrefix)
		space := strings.IndexByte(rest, ' ')
		if space <= 0 {
			t.Fatalf("malformed body reference %q", field)
		}
		return true, rest[:space], ""
	}
	if idx := strings.LastIndex(field, "\n"+captureBodyMarkerPrefix); idx >= 0 && strings.HasSuffix(field, "]") {
		marker := field[idx+1+len(captureBodyMarkerPrefix) : len(field)-1]
		if !strings.ContainsRune(marker, ' ') && marker != "" {
			body := field[:idx]
			if got := bodyDigest(body); got != marker {
				t.Fatalf("full body digest mismatch: tag=%q computed=%q", marker, got)
			}
			return false, marker, body
		}
	}
	return false, "", field
}

// assertCaptureReferencesResolve verifies that every reference across all parts
// of path names a digest whose full body appeared earlier in the capture, and
// that no part exceeds maxBytes (when maxBytes > 0).
func assertCaptureReferencesResolve(t *testing.T, path string, maxBytes int64) (rows int, refs int, fullBodies int) {
	t.Helper()
	parts, err := debugretention.Parts(path)
	testutil.FailErr(t, "list capture parts", err)
	if len(parts) == 0 {
		parts = []string{path}
	}
	var entries []llmCaptureEntry
	for _, p := range parts {
		raw, err := os.ReadFile(p)
		testutil.FailErr(t, "read capture file", err)
		if maxBytes > 0 && int64(len(raw)) > maxBytes {
			t.Fatalf("capture part %s size %d exceeds cap %d", filepath.Base(p), len(raw), maxBytes)
		}
		entries = append(entries, readJSONL[llmCaptureEntry](t, p)...)
	}
	seen := make(map[string]struct{})
	checkField := func(rowIdx, msgIdx int, kind, content string) {
		isRef, digest, _ := parseCaptureField(t, content)
		if isRef {
			refs++
			if _, ok := seen[digest]; !ok {
				t.Fatalf("row %d msg %d (%s): dangling reference to digest %q (seen=%d)", rowIdx, msgIdx, kind, digest, len(seen))
			}
			return
		}
		if digest != "" {
			fullBodies++
			seen[digest] = struct{}{}
		}
	}
	for rowIdx, entry := range entries {
		for msgIdx, msg := range entry.Messages {
			checkField(rowIdx, msgIdx, "content", msg.Content)
			if msg.ToolResult != nil {
				checkField(rowIdx, msgIdx, "tool_result", msg.ToolResult.Content)
			}
		}
	}
	return len(entries), refs, fullBodies
}

func makeLongBody(id int, runes int) string {
	prefix := fmt.Sprintf("body-%04d:", id)
	if runes <= len(prefix) {
		return prefix
	}
	return prefix + strings.Repeat(string(rune('a'+(id%26))), runes-len(prefix))
}

func writeEntryWithRefs(log *jsonlDebugLog, call string, msgs []api.Message) {
	redacted := RedactMessagesForCapture(msgs)
	entry := llmCaptureEntry{
		ProviderID: "mock",
		Model:      "mock",
		Call:       call,
		SessionID:  "sess-test",
	}
	log.writeWithBodyRefs(func(refs *stagedBodyRefs) any {
		built := entry
		built.Messages = dedupeMessageBodies(redacted, refs)
		return built
	})
}

func TestCaptureBodyReferencesResolveAcrossTruncations(t *testing.T) {
	pool := make([]string, 8)
	for i := range pool {
		pool[i] = makeLongBody(i, bodyRefRunes+64+(i*37))
	}

	caps := []int64{2500, 4200, 6500}
	for seedIdx, capBytes := range caps {
		t.Run(fmt.Sprintf("cap=%d", capBytes), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), fmt.Sprintf("cap-%d.jsonl", capBytes))
			log, err := openJSONLDebugLogWithCap(path, capBytes)
			testutil.FailErr(t, "open capped log", err)
			defer log.close()

			rng := rand.New(rand.NewPCG(uint64(100+seedIdx), uint64(200+seedIdx)))
			totalRefsSeen := 0

			for step := range 80 {
				msgCount := 1 + rng.IntN(3)
				msgs := make([]api.Message, 0, msgCount)
				for range msgCount {
					body := pool[rng.IntN(len(pool))]
					msg := api.Message{
						Role:    api.MessageRoleUser,
						Content: body,
					}
					if rng.IntN(3) == 0 {
						msg.ToolResult = &api.ToolResult{
							Content: pool[rng.IntN(len(pool))],
						}
					}
					msgs = append(msgs, msg)
				}
				call := "stream"
				if step%5 == 0 {
					call = "prepare"
				}
				writeEntryWithRefs(log, call, msgs)

				_, refs, _ := assertCaptureReferencesResolve(t, path, capBytes)
				totalRefsSeen += refs
			}

			parts, err := debugretention.Parts(path)
			testutil.FailErr(t, "list parts", err)
			if len(parts) < 3 {
				t.Fatalf("cap=%d: expected multiple part files, got %d", capBytes, len(parts))
			}
			if totalRefsSeen == 0 {
				t.Fatalf("cap=%d: expected at least one body reference across writes", capBytes)
			}
		})
	}
}

func TestCaptureBodyReferencesResolveWithOversizedRecordsInterleaved(t *testing.T) {
	const capBytes = 3200
	path := filepath.Join(t.TempDir(), "oversized.jsonl")
	log, err := openJSONLDebugLogWithCap(path, capBytes)
	testutil.FailErr(t, "open capped log", err)
	defer log.close()

	bodyA := makeLongBody(1, bodyRefRunes+100)
	bodyB := makeLongBody(2, bodyRefRunes+120)
	bodyC := makeLongBody(3, bodyRefRunes+140)
	oversizedBody := makeLongBody(99, int(capBytes)+500)
	nearCapBody := makeLongBody(50, 2600)

	// 1. Write bodyA (fits).
	writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyA}})
	assertCaptureReferencesResolve(t, path, capBytes)

	// 2. Interleave a record larger than cap even when deduped (carries bodyA + oversizedBody + bodyB).
	writeEntryWithRefs(log, "stream", []api.Message{
		{Role: api.MessageRoleUser, Content: bodyA},
		{Role: api.MessageRoleUser, Content: oversizedBody},
		{Role: api.MessageRoleUser, Content: bodyB},
	})
	assertCaptureReferencesResolve(t, path, capBytes)

	// 3. bodyB was in the refused oversized record, so it MUST be emitted in full now.
	writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyB}})
	_, _, fullBodies := assertCaptureReferencesResolve(t, path, capBytes)
	if fullBodies < 2 {
		t.Fatalf("expected bodyB to be written in full after oversized refusal, fullBodies=%d", fullBodies)
	}

	// 4. Write a record that fits cap when deduped (ref bodyA + nearCapBody)
	//    and rolls over into part 2; bodyA is referenced from part 1 and
	//    nearCapBody is written in full once in part 2.
	writeEntryWithRefs(log, "stream", []api.Message{
		{Role: api.MessageRoleUser, Content: bodyA},
		{Role: api.MessageRoleUser, Content: nearCapBody},
	})
	assertCaptureReferencesResolve(t, path, capBytes)

	// 5. Now write nearCapBody alone; it is referenced from part 2 rather than repeated.
	writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: nearCapBody}})
	rows, refs, fullBodies := assertCaptureReferencesResolve(t, path, capBytes)
	if rows != 4 || refs != 2 || fullBodies != 3 {
		t.Fatalf("after nearCapBody write: rows=%d refs=%d fullBodies=%d, want 4/2/3", rows, refs, fullBodies)
	}

	// 6. Generated interleaved sequence of normal and oversized records.
	pool := []string{bodyA, bodyB, bodyC}
	rng := rand.New(rand.NewPCG(77, 88))
	for step := range 50 {
		if step%4 == 0 {
			writeEntryWithRefs(log, "stream", []api.Message{
				{Role: api.MessageRoleUser, Content: pool[rng.IntN(len(pool))]},
				{Role: api.MessageRoleUser, Content: makeLongBody(1000+step, int(capBytes)+200)},
			})
		} else {
			writeEntryWithRefs(log, "stream", []api.Message{
				{Role: api.MessageRoleUser, Content: pool[rng.IntN(len(pool))]},
				{Role: api.MessageRoleUser, Content: pool[rng.IntN(len(pool))]},
			})
		}
		assertCaptureReferencesResolve(t, path, capBytes)
	}
}

// partialWriteStream wraps a real *os.File to inject deterministic 0-byte or
// nonzero partial writes and rollback failures through debugretention.NewFile.
type partialWriteStream struct {
	*os.File
	failNext       bool
	partialBytes   int
	failTruncate   bool
	failWriteError error
}

func (s *partialWriteStream) Write(p []byte) (int, error) {
	if s.failNext {
		s.failNext = false
		err := s.failWriteError
		if err == nil {
			err = io.ErrShortWrite
		}
		if s.partialBytes > 0 {
			limit := s.partialBytes
			if limit > len(p) {
				limit = len(p)
			}
			s.partialBytes = 0
			n, wErr := s.File.Write(p[:limit])
			if wErr != nil {
				return n, wErr
			}
			return n, err
		}
		return 0, err
	}
	return s.File.Write(p)
}

func (s *partialWriteStream) Truncate(size int64) error {
	if s.failTruncate {
		s.failTruncate = false
		return errors.New("injected truncate error")
	}
	return s.File.Truncate(size)
}

func openLogWithPartialStream(t *testing.T, path string, maxBytes int64) (*partialWriteStream, *jsonlDebugLog) {
	t.Helper()
	raw, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- temp test file
	testutil.FailErr(t, "open raw file", err)
	stream := &partialWriteStream{File: raw}
	file, err := debugretention.NewFile(stream, 0, maxBytes)
	testutil.FailErr(t, "new debugretention file", err)
	return stream, &jsonlDebugLog{path: path, f: file}
}

func TestCaptureBodyReferencesDropClaimsOnWriteFailure(t *testing.T) {
	t.Run("non-truncating write failure drops provisional claims", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fail-append.jsonl")
		stream, log := openLogWithPartialStream(t, path, 64<<10)
		defer log.close()

		bodyA := makeLongBody(1, bodyRefRunes+50)
		bodyB := makeLongBody(2, bodyRefRunes+50)

		// Record 1 succeeds with bodyA.
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyA}})

		// Record 2 fails with 0 bytes written while staging bodyB.
		stream.failNext = true
		writeEntryWithRefs(log, "stream", []api.Message{
			{Role: api.MessageRoleUser, Content: bodyA},
			{Role: api.MessageRoleUser, Content: bodyB},
		})
		if stream.failNext {
			t.Fatal("expected injected non-truncating write failure to trigger")
		}

		// Record 3 succeeds: bodyA is referenced, bodyB MUST be emitted in full.
		writeEntryWithRefs(log, "stream", []api.Message{
			{Role: api.MessageRoleUser, Content: bodyA},
			{Role: api.MessageRoleUser, Content: bodyB},
		})

		rows, refs, fullBodies := assertCaptureReferencesResolve(t, path, 64<<10)
		if rows != 2 || refs != 1 || fullBodies != 2 {
			t.Fatalf("after non-truncating failure recovery: rows=%d refs=%d fullBodies=%d, want 2/1/2", rows, refs, fullBodies)
		}
	})

	t.Run("nonzero partial write on append rolls back cleanly and preserves prior rows", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "partial-append.jsonl")
		stream, log := openLogWithPartialStream(t, path, 64<<10)
		defer log.close()

		bodyA := makeLongBody(1, bodyRefRunes+50)
		bodyB := makeLongBody(2, bodyRefRunes+50)

		// Record 1 succeeds with bodyA.
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyA}})

		// Record 2 writes a 32-byte partial JSON prefix to disk, then fails.
		stream.failNext = true
		stream.partialBytes = 32
		writeEntryWithRefs(log, "stream", []api.Message{
			{Role: api.MessageRoleUser, Content: bodyA},
			{Role: api.MessageRoleUser, Content: bodyB},
		})
		if stream.failNext || stream.partialBytes != 0 {
			t.Fatal("expected injected partial append write failure to trigger")
		}

		// Record 3 writes full bodyB (and references bodyA); Record 4 references bodyB.
		writeEntryWithRefs(log, "stream", []api.Message{
			{Role: api.MessageRoleUser, Content: bodyA},
			{Role: api.MessageRoleUser, Content: bodyB},
		})
		writeEntryWithRefs(log, "stream", []api.Message{
			{Role: api.MessageRoleUser, Content: bodyB},
		})

		// Earlier row (bodyA) is preserved, every line parses as valid JSONL, and all refs resolve.
		rows, refs, fullBodies := assertCaptureReferencesResolve(t, path, 64<<10)
		if rows != 3 || refs != 2 || fullBodies != 2 {
			t.Fatalf("after partial append recovery: rows=%d refs=%d fullBodies=%d, want 3/2/2", rows, refs, fullBodies)
		}
	})

	t.Run("nonzero partial write after rollover truncation rolls back to zero and clears refs", func(t *testing.T) {
		const capBytes = 2100
		bodyA := makeLongBody(1, 800)
		bodyB := makeLongBody(2, 800)

		cases := []struct {
			name string
			body string
		}{
			{name: "prior committed body A is emitted in full", body: bodyA},
			{name: "provisional body B is emitted in full", body: bodyB},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "partial-rollover.jsonl")
				stream, log := openLogWithPartialStream(t, path, capBytes)
				defer log.close()

				// Record 1 fills ~1000 bytes of the 2100-byte cap with bodyA.
				writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyA}})

				// Record 2 triggers rollover truncation, writes a 32-byte partial JSON prefix, then fails.
				stream.failNext = true
				stream.partialBytes = 32
				writeEntryWithRefs(log, "stream", []api.Message{
					{Role: api.MessageRoleUser, Content: bodyA},
					{Role: api.MessageRoleUser, Content: bodyB},
				})
				if stream.failNext || stream.partialBytes != 0 {
					t.Fatal("expected injected partial rollover write failure to trigger")
				}

				// Record 3 writes tc.body in full at offset 0; Record 4 references tc.body.
				writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: tc.body}})
				writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: tc.body}})

				rows, refs, fullBodies := assertCaptureReferencesResolve(t, path, capBytes)
				if rows != 2 || refs != 1 || fullBodies != 1 {
					t.Fatalf("after partial rollover recovery (%s): rows=%d refs=%d fullBodies=%d, want 2/1/1", tc.name, rows, refs, fullBodies)
				}
			})
		}
	})

	t.Run("partial write rollback failure fails closed without gluing or committing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "partial-rollback-fail.jsonl")
		stream, log := openLogWithPartialStream(t, path, 64<<10)
		defer log.close()

		bodyA := makeLongBody(1, bodyRefRunes+50)
		bodyB := makeLongBody(2, bodyRefRunes+50)

		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyA}})

		// Inject a 32-byte partial write whose rollback Truncate also fails.
		stream.failNext = true
		stream.partialBytes = 32
		stream.failTruncate = true
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyB}})

		rawAfterFail, err := os.ReadFile(path)
		testutil.FailErr(t, "read after rollback failure", err)

		// Subsequent writes must fail closed: no bytes glued onto the broken tail,
		// and bodyB must not be committed.
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyB}})
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: bodyB}})

		rawAfterRetry, err := os.ReadFile(path)
		testutil.FailErr(t, "read after retries", err)
		if len(rawAfterRetry) != len(rawAfterFail) {
			t.Fatalf("expected fail-closed stream to stay at %d bytes, grew to %d", len(rawAfterFail), len(rawAfterRetry))
		}
		if _, committed := log.refs.seen[bodyDigest(bodyB)]; committed {
			t.Fatal("expected bodyB not to be committed after fail-closed write")
		}
	})
}

func TestCaptureBodyDeduplicationWithinAndPastIndexBound(t *testing.T) {
	t.Run("within index bound writes body once and references thereafter", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dedupe.jsonl")
		log, err := openJSONLDebugLogWithCap(path, 1<<20)
		testutil.FailErr(t, "open log", err)
		defer log.close()
		log.refs = newBodyRefs(4)

		bodies := []string{
			makeLongBody(1, bodyRefRunes+300),
			makeLongBody(2, bodyRefRunes+300),
		}
		// Write 5 records each carrying both bodies.
		for range 5 {
			writeEntryWithRefs(log, "stream", []api.Message{
				{Role: api.MessageRoleSystem, Content: bodies[0]},
				{Role: api.MessageRoleUser, Content: bodies[1]},
			})
		}

		rows, refs, fullBodies := assertCaptureReferencesResolve(t, path, 1<<20)
		if rows != 5 || fullBodies != 2 || refs != 8 {
			t.Fatalf("rows=%d fullBodies=%d refs=%d, want 5/2/8", rows, fullBodies, refs)
		}

		entries := readJSONL[llmCaptureEntry](t, path)
		firstRowBytes := len(entries[0].Messages[0].Content) + len(entries[0].Messages[1].Content)
		var repeatedRowsBytes int
		for _, entry := range entries[1:] {
			repeatedRowsBytes += len(entry.Messages[0].Content) + len(entry.Messages[1].Content)
		}
		if repeatedRowsBytes >= firstRowBytes {
			t.Fatalf("expected repeated rows (%d bytes across 4 rows) to be smaller than first row (%d bytes)", repeatedRowsBytes, firstRowBytes)
		}
	})

	t.Run("past index bound re-emits evicted body in full and preserves invariant", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "evict.jsonl")
		log, err := openJSONLDebugLogWithCap(path, 1<<20)
		testutil.FailErr(t, "open log", err)
		defer log.close()
		log.refs = newBodyRefs(2)

		b0 := makeLongBody(0, bodyRefRunes+40)
		b1 := makeLongBody(1, bodyRefRunes+40)
		b2 := makeLongBody(2, bodyRefRunes+40)

		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: b0}})
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: b1}})
		// b2 evicts b0 from the 2-entry index.
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: b2}})
		// b0 is no longer in the index so it is written in full again.
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: b0}})
		// b0 is now back in the index so it is referenced.
		writeEntryWithRefs(log, "stream", []api.Message{{Role: api.MessageRoleUser, Content: b0}})

		rows, refs, fullBodies := assertCaptureReferencesResolve(t, path, 1<<20)
		if rows != 5 || fullBodies != 4 || refs != 1 {
			t.Fatalf("rows=%d fullBodies=%d refs=%d, want 5/4/1", rows, fullBodies, refs)
		}
	})
}

func TestManifestTaskHintForRepeatedLongFirstMessage(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "requests.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	CloseLLMDebug()
	t.Cleanup(CloseLLMDebug)

	longTask := makeLongBody(10, bodyRefRunes+200)
	wantHint := curationctx.TruncateTaskHint(longTask)
	if wantHint == "" {
		t.Fatal("expected non-empty truncated task hint")
	}

	// Session 1 sees longTask first.
	LogLLMRequest("mock", "mock", "stream", []api.Message{
		{Role: api.MessageRoleUser, Content: longTask},
	}, nil, LLMRequestTiming{}, LLMUsageCapture{}, LLMRequestDebug{SessionID: "sess-1"}, nil, "")

	// Session 2 starts with the exact same longTask (referenced in requests.jsonl).
	LogLLMRequest("mock", "mock", "stream", []api.Message{
		{Role: api.MessageRoleUser, Content: longTask},
	}, nil, LLMRequestTiming{}, LLMUsageCapture{}, LLMRequestDebug{SessionID: "sess-2"}, nil, "")

	// Preparation logs longTask2 first, then session 3's request uses longTask2.
	longTask2 := makeLongBody(11, bodyRefRunes+200)
	wantHint2 := curationctx.TruncateTaskHint(longTask2)
	LogLLMPreparation("mock", "mock", "sess-3", []api.Message{
		{Role: api.MessageRoleUser, Content: longTask2},
	}, nil, time.Millisecond, "")
	LogLLMRequest("mock", "mock", "stream", []api.Message{
		{Role: api.MessageRoleUser, Content: longTask2},
	}, nil, LLMRequestTiming{}, LLMUsageCapture{}, LLMRequestDebug{SessionID: "sess-3"}, nil, "")

	_, refs, fullBodies := assertCaptureReferencesResolve(t, logPath, 0)
	if fullBodies != 2 || refs != 2 {
		t.Fatalf("requests.jsonl fullBodies=%d refs=%d, want 2/2", fullBodies, refs)
	}

	manifest := readJSONL[sessionManifestEntry](t, filepath.Join(dir, debugpaths.Name(debugpaths.KindSessions)))
	if len(manifest) != 3 {
		t.Fatalf("manifest rows = %d, want 3", len(manifest))
	}
	if manifest[0].SessionID != "sess-1" || manifest[0].Task != wantHint {
		t.Fatalf("sess-1 manifest task = %q, want %q", manifest[0].Task, wantHint)
	}
	if manifest[1].SessionID != "sess-2" || manifest[1].Task != wantHint {
		t.Fatalf("sess-2 manifest task = %q, want %q", manifest[1].Task, wantHint)
	}
	if manifest[2].SessionID != "sess-3" || manifest[2].Task != wantHint2 {
		t.Fatalf("sess-3 manifest task = %q, want %q", manifest[2].Task, wantHint2)
	}
}

func TestCaptureLogsOwnIndependentReferenceSets(t *testing.T) {
	dir := t.TempDir()
	path1 := filepath.Join(dir, "one.jsonl")
	path2 := filepath.Join(dir, "two.jsonl")
	log1, err := openJSONLDebugLogWithCap(path1, 64<<10)
	testutil.FailErr(t, "open log1", err)
	defer log1.close()
	log2, err := openJSONLDebugLogWithCap(path2, 64<<10)
	testutil.FailErr(t, "open log2", err)
	defer log2.close()

	body := makeLongBody(42, bodyRefRunes+100)
	writeEntryWithRefs(log1, "stream", []api.Message{{Role: api.MessageRoleUser, Content: body}})
	writeEntryWithRefs(log2, "stream", []api.Message{{Role: api.MessageRoleUser, Content: body}})

	_, refs1, full1 := assertCaptureReferencesResolve(t, path1, 64<<10)
	_, refs2, full2 := assertCaptureReferencesResolve(t, path2, 64<<10)
	if refs1 != 0 || full1 != 1 || refs2 != 0 || full2 != 1 {
		t.Fatalf("log1=(refs=%d full=%d) log2=(refs=%d full=%d), want 0/1 each", refs1, full1, refs2, full2)
	}
}
