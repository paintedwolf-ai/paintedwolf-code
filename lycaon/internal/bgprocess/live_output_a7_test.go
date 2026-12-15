package bgprocess

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

type testLiveOutputSink struct {
	mu        sync.Mutex
	dirs      map[string]string
	retained  []LiveEndedRetention
	retainErr error
	maxBytes  int64
}

func (s *testLiveOutputSink) SessionOutputDir(sessionID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.dirs[sessionID]
	return d, ok
}

func (s *testLiveOutputSink) RetainEndedFiles(_ context.Context, req LiveEndedRetention) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retainErr != nil {
		return s.retainErr
	}
	s.retained = append(s.retained, req)
	return nil
}

func (s *testLiveOutputSink) MaxSessionBytes() int64 {
	return s.maxBytes
}

func TestVTStripperChunkBoundariesAndMultibyte(t *testing.T) {
	// Split CSI color, OSC title (BEL + ST), DCS string, CRLF, and multibyte UTF-8
	// ("héllo 世界 🚀") across 1-byte chunks and multi-byte chunks.
	input := "\x1b[31;1mhéllo\x1b[0m \x1b]0;window title\x07世界\r\n" +
		"\x1b]2;st-title\x1b\\🚀\x1bPignored-dcs\x1b\\ done\x1b[2K\r" +
		"\x1b[32mgreen"
	want := "héllo 世界\n🚀 donegreen"

	// 1-byte streaming chunks.
	var st VTStripper
	var got strings.Builder
	for i := 0; i < len(input); i++ {
		got.WriteString(st.Write([]byte{input[i]}))
	}
	got.WriteString(st.Flush())
	if got.String() != want {
		t.Fatalf("1-byte chunk strip = %q, want %q", got.String(), want)
	}
	if !st.StrippedAny() {
		t.Fatal("expected StrippedAny() = true")
	}

	// Incomplete trailing escape sequence is held back when eof=false and discarded at eof=true.
	liveOut, _ := StripVTFrom(VTSnapshot{}, "hello\x1b[31", false)
	if liveOut != "hello" {
		t.Fatalf("live partial ESC = %q, want %q", liveOut, "hello")
	}
	eofOut, _ := StripVTFrom(VTSnapshot{}, "hello\x1b[31", true)
	if eofOut != "hello" {
		t.Fatalf("eof partial ESC = %q, want %q", eofOut, "hello")
	}

	// Stray UTF-8 continuation bytes at the start (e.g. after ring-buffer eviction) are dropped cleanly.
	evicted, _ := StripVTFrom(VTSnapshot{}, "\x80\x81clean", true)
	if evicted != "clean" {
		t.Fatalf("stray continuation strip = %q, want %q", evicted, "clean")
	}
}

func testProjectorWithLiterals(literals ...string) *captureprojection.Projector {
	matcher := &secretmatch.Matcher{}
	if len(literals) > 0 {
		matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
			vals := make([]secretmatch.HarvestedValue, 0, len(literals))
			for _, lit := range literals {
				vals = append(vals, secretmatch.HarvestedValue{
					Secret:         lit,
					RuleID:         secretmatch.ManagedRuleID,
					Title:          secretmatch.ManagedRuleTitle,
					Source:         secretmatch.SourceRememberedMatch,
					NonDisclosable: true,
					Reference:      commandEchoReference,
				})
			}
			return vals
		})
	}
	return captureprojection.New(matcher, nil)
}

func newTestLiveReg(ringBytes int, sink LiveOutputSink, projector *captureprojection.Projector) *Registry {
	reg := NewRegistry(Config{RingBufferBytes: ringBytes}, Hooks{})
	reg.Output.SetCaptureProjector(projector)
	reg.SetLiveOutputSink(sink)
	return reg
}

func TestLiveOutputJobLifecycleAndScreening(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{
		dirs:     map[string]string{"sess-1": outDir},
		maxBytes: 1 << 20,
	}

	// Synthetic secret sentinel split across two chunks.
	sentinel := "sk-live-a7test99887766554433221100"
	reg := newTestLiveReg(1024, sink, testProjectorWithLiterals(sentinel))

	proc := &Process{
		Handle:        "job-a7-1",
		SessionID:     "sess-1",
		ProjectID:     "proj-1",
		RootSessionID: "sess-1",
		running:       true,
		processRuntimeState: processRuntimeState{
			startedAt: time.Now().UTC(),
			done:      make(chan struct{}),
		},
		processIOState: processIOState{
			buffer:     NewRingBuffer(1024),
			originTool: "command",
			toolCallID: "call-1",
		},
	}
	reg.jobs.mu.Lock()
	reg.jobs.sessions["sess-1"] = map[string]*Process{proc.Handle: proc}
	reg.jobs.mu.Unlock()

	// Initial silent start publication.
	reg.Output.scheduleLiveOutput(ctx, proc, true)
	statusPath := filepath.Join(outDir, "jobs", proc.Handle, "status.json")
	outputPath := filepath.Join(outDir, "jobs", proc.Handle, "output.txt")
	netPath := filepath.Join(outDir, "jobs", proc.Handle, "network.jsonl")

	st1 := readStatusJSON(t, statusPath)
	if st1.State != "live" || !st1.Running || st1.Generation != 1 || st1.HasOutput {
		t.Fatalf("initial status = %+v", st1)
	}

	// Approval pause & resume reflected in status.json.
	endWait := reg.BeginPersonWait(t.Context(), "sess-1", proc.Handle)
	stPause := readStatusJSON(t, statusPath)
	if !stPause.AwaitingApproval || stPause.Generation <= st1.Generation {
		t.Fatalf("expected awaiting_approval=true, got %+v", stPause)
	}
	endWait()
	stResume := readStatusJSON(t, statusPath)
	if stResume.AwaitingApproval {
		t.Fatalf("expected awaiting_approval=false after release, got %+v", stResume)
	}

	// Write interleaved stdout/stderr with secret sentinel split across chunks.
	proc.buffer.Append("stdout", []byte("start "+sentinel[:12]))
	proc.buffer.Append("stderr", []byte(sentinel[12:]+" end\n"))
	reg.Output.scheduleLiveOutput(ctx, proc, true)

	rawOut, err := os.ReadFile(outputPath)
	testutil.FailErr(t, "read output.txt", err)
	if strings.Contains(string(rawOut), sentinel) {
		t.Fatalf("secret sentinel leaked into output.txt: %q", string(rawOut))
	}
	if !strings.Contains(string(rawOut), "start ") || !strings.Contains(string(rawOut), " end\n") {
		t.Fatalf("expected non-secret text preserved in output.txt, got %q", string(rawOut))
	}

	stLive := readStatusJSON(t, statusPath)
	if !stLive.HasOutput || stLive.LastActivityAt == "" {
		t.Fatalf("expected has_output and last_activity_at, got %+v", stLive)
	}
	verifyFileDigest(t, outputPath, stLive.Files["output.txt"], stLive.Generation)
	verifyFileDigest(t, netPath, stLive.Files["network.jsonl"], stLive.Generation)

	// Finalize: ended status must be published after durable retention.
	reg.jobs.mu.Lock()
	proc.running = false
	proc.hasExit = true
	proc.exitCode = 0
	proc.reason = TerminationExited
	proc.finishedAt = time.Now().UTC()
	reg.jobs.mu.Unlock()

	reg.Output.finalizeLiveOutput(ctx, proc)
	stEnded := readStatusJSON(t, statusPath)
	if stEnded.State != "ended" || stEnded.Running || stEnded.ExitCode == nil || *stEnded.ExitCode != 0 {
		t.Fatalf("ended status = %+v", stEnded)
	}
	if stEnded.Generation <= stLive.Generation {
		t.Fatalf("expected generation to advance on finalize: %d <= %d", stEnded.Generation, stLive.Generation)
	}
	sink.mu.Lock()
	retainedCount := len(sink.retained)
	sink.mu.Unlock()
	if retainedCount != 1 {
		t.Fatalf("expected 1 durable retention call on finalize, got %d", retainedCount)
	}
}

func TestLiveOutputScreeningUnavailablePublishesNoRawBytes(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-noscreen": outDir}}

	// Nil projector simulates unavailable screening.
	reg := newTestLiveReg(1024, sink, nil)

	proc := &Process{
		Handle:    "job-noscreen",
		SessionID: "sess-noscreen",
		ProjectID: "proj-1",
		running:   true,
		processRuntimeState: processRuntimeState{
			startedAt: time.Now().UTC(),
			done:      make(chan struct{}),
		},
		processIOState: processIOState{
			buffer: NewRingBuffer(1024),
		},
	}
	proc.buffer.Append("stdout", []byte("SENSITIVE_UNSCREENED_RAW_BYTES"))
	reg.Output.scheduleLiveOutput(ctx, proc, true)

	outBytes, err := os.ReadFile(filepath.Join(outDir, "jobs", proc.Handle, "output.txt"))
	testutil.FailErr(t, "read output.txt", err)
	if len(outBytes) != 0 {
		t.Fatalf("expected empty output.txt when screening unavailable, got %q", string(outBytes))
	}
	st := readStatusJSON(t, filepath.Join(outDir, "jobs", proc.Handle, "status.json"))
	if !st.ScreeningUnavailable {
		t.Fatalf("expected screening_unavailable=true, got %+v", st)
	}
}

func TestLiveOutputRingEvictionExposesLatestSuffixAndCapPreservesDiagnostics(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{
		dirs:     map[string]string{"sess-evict": outDir},
		maxBytes: 128, // tight cap to verify newest diagnostics survive
	}
	reg := newTestLiveReg(256, sink, testProjectorWithLiterals())

	proc := &Process{
		Handle:    "job-evict",
		SessionID: "sess-evict",
		ProjectID: "proj-1",
		running:   true,
		processRuntimeState: processRuntimeState{
			startedAt: time.Now().UTC(),
			done:      make(chan struct{}),
		},
		processIOState: processIOState{
			buffer: NewRingBuffer(256),
		},
	}
	for i := 0; i < 10; i++ {
		proc.buffer.Append("stdout", []byte(strings.Repeat("old-chunk-", 6)+"\n"))
	}
	proc.buffer.Append("stderr", []byte("NEWEST_DIAGNOSTIC_MARKER\n"))
	reg.Output.scheduleLiveOutput(ctx, proc, true)

	outBytes, err := os.ReadFile(filepath.Join(outDir, "jobs", proc.Handle, "output.txt"))
	testutil.FailErr(t, "read output.txt", err)
	if !strings.Contains(string(outBytes), "NEWEST_DIAGNOSTIC_MARKER") {
		t.Fatalf("expected newest diagnostic to survive eviction/cap, got %q", string(outBytes))
	}
	st := readStatusJSON(t, filepath.Join(outDir, "jobs", proc.Handle, "status.json"))
	if !st.Truncated || st.EvictedBytes <= 0 || !st.Capped {
		t.Fatalf("expected truncated/evicted/capped status, got %+v", st)
	}
}

func readStatusJSON(t *testing.T, path string) LiveOutputStatus {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read status.json", err)
	var st LiveOutputStatus
	testutil.FailErr(t, "unmarshal status.json", json.Unmarshal(raw, &st))
	return st
}

func verifyFileDigest(t *testing.T, path string, meta LiveOutputFileMeta, gen uint64) {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read data file", err)
	sum := sha256.Sum256(raw)
	actual := hex.EncodeToString(sum[:])
	if meta.SHA256 != actual {
		t.Fatalf("digest mismatch for %s: status=%s actual=%s", path, meta.SHA256, actual)
	}
	if meta.Bytes != int64(len(raw)) {
		t.Fatalf("byte count mismatch for %s: status=%d actual=%d", path, meta.Bytes, len(raw))
	}
	if meta.Generation != gen {
		t.Fatalf("generation mismatch for %s: meta=%d status=%d", path, meta.Generation, gen)
	}
}

func TestLiveOutputConcurrentPublishAndRemovalRace(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-race": outDir}, maxBytes: 1 << 20}
	reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())

	for i := 0; i < 16; i++ {
		handle := "job-race-" + string(rune('a'+i))
		proc := &Process{
			Handle:    handle,
			SessionID: "sess-race",
			ProjectID: "proj-1",
			running:   true,
			processRuntimeState: processRuntimeState{
				startedAt: time.Now().UTC(),
				done:      make(chan struct{}),
			},
			processIOState: processIOState{buffer: NewRingBuffer(1024)},
		}
		reg.jobs.mu.Lock()
		if reg.jobs.sessions["sess-race"] == nil {
			reg.jobs.sessions["sess-race"] = make(map[string]*Process)
		}
		reg.jobs.sessions["sess-race"][handle] = proc
		reg.jobs.mu.Unlock()

		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 10; j++ {
				proc.buffer.Append("stdout", []byte("chunk\n"))
				_ = reg.Output.publishLiveOutput(ctx, proc, false)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			reg.jobs.remove("sess-race", handle)
		}()
		close(start)
		wg.Wait()
	}
}

func TestLiveOutputFinalizationDeferAndFailureDiagnostics(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-fin": outDir}, maxBytes: 1 << 20}
	reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())

	proc := &Process{
		Handle:    "job-fin-1",
		SessionID: "sess-fin",
		ProjectID: "proj-1",
		running:   true,
		processRuntimeState: processRuntimeState{
			startedAt: time.Now().UTC(),
			done:      make(chan struct{}),
		},
		processIOState: processIOState{buffer: NewRingBuffer(1024)},
	}
	reg.jobs.mu.Lock()
	reg.jobs.sessions["sess-fin"] = map[string]*Process{proc.Handle: proc}
	reg.jobs.mu.Unlock()

	// Initial live publication.
	testutil.FailErr(t, "initial live publish", reg.Output.publishLiveOutput(ctx, proc, false))
	statusPath := filepath.Join(outDir, "jobs", proc.Handle, "status.json")
	st1 := readStatusJSON(t, statusPath)
	if st1.State != "live" || !st1.Running {
		t.Fatalf("expected live status, got %+v", st1)
	}

	// Simulate process exit BEFORE finalizeLiveOutput runs: a coalesced live publish
	// must NOT expose state="ended".
	reg.jobs.mu.Lock()
	proc.running = false
	proc.hasExit = true
	proc.exitCode = 0
	proc.reason = TerminationExited
	proc.finishedAt = time.Now().UTC()
	reg.jobs.mu.Unlock()
	proc.buffer.Append("stdout", []byte("delayed final chunk\n"))

	testutil.FailErr(t, "coalesced publish after exit", reg.Output.publishLiveOutput(ctx, proc, false))
	stStillLive := readStatusJSON(t, statusPath)
	if stStillLive.State != "live" || stStillLive.Generation != st1.Generation {
		t.Fatalf("non-finalizing publish must not publish ended status: %+v", stStillLive)
	}

	// Inject retention failure: finalizeLiveOutput must return error, record honest
	// failure diagnostics in status.json, and NOT mark finalized=true.
	sink.mu.Lock()
	sink.retainErr = errors.New("injected blobstore failure")
	sink.mu.Unlock()
	if err := reg.Output.finalizeLiveOutput(ctx, proc); err == nil {
		t.Fatal("expected error from finalizeLiveOutput on retention failure")
	}
	if proc.liveOut.finalized.Load() {
		t.Fatal("finalized must remain false after retention failure")
	}
	stFail := readStatusJSON(t, statusPath)
	if !stFail.FinalizationIncomplete || stFail.RetentionDiagnostic != diagRetentionFailed {
		t.Fatalf("expected bounded safe failure diagnostic in status.json, got %+v", stFail)
	}
	rawFail, err := os.ReadFile(statusPath)
	testutil.FailErr(t, "read status.json after retention failure", err)
	if strings.Contains(string(rawFail), "injected blobstore failure") {
		t.Fatalf("raw Go error string must not leak into status.json: %s", string(rawFail))
	}

	// Clear retention failure and retry finalization: succeeds cleanly.
	sink.mu.Lock()
	sink.retainErr = nil
	sink.mu.Unlock()
	testutil.FailErr(t, "retry finalize", reg.Output.finalizeLiveOutput(ctx, proc))
	if !proc.liveOut.finalized.Load() {
		t.Fatal("expected finalized=true after successful retry")
	}
	stDone := readStatusJSON(t, statusPath)
	if stDone.State != "ended" || stDone.FinalizationIncomplete || stDone.RetentionDiagnostic != "" {
		t.Fatalf("expected clean ended status after retry, got %+v", stDone)
	}
}

func TestLiveOutputAggregateSessionBudgetAndValidJSONL(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-cap": outDir}, maxBytes: 220}
	reg := newTestLiveReg(4096, sink, testProjectorWithLiterals())

	proc1 := &Process{
		Handle:              "job-cap-1",
		SessionID:           "sess-cap",
		ProjectID:           "proj-1",
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(4096)},
	}
	proc2 := &Process{
		Handle:              "job-cap-2",
		SessionID:           "sess-cap",
		ProjectID:           "proj-1",
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(4096)},
	}
	reg.jobs.mu.Lock()
	reg.jobs.sessions["sess-cap"] = map[string]*Process{proc1.Handle: proc1, proc2.Handle: proc2}
	reg.jobs.mu.Unlock()

	// proc1 consumes 120 bytes of the 220-byte session budget.
	proc1.buffer.Append("stdout", []byte(strings.Repeat("A", 120)))
	testutil.FailErr(t, "publish proc1", reg.Output.publishLiveOutput(ctx, proc1, false))

	// proc2 has 100 bytes remaining across both output.txt and network.jsonl.
	proc2.buffer.Append("stdout", []byte(strings.Repeat("B", 120)))
	// Verify cutTailJSONL keeps only complete valid JSON lines.
	hosts := []confine.EgressHost{
		{Host: "one.example.com", Allowed: true},
		{Host: "two.example.com", Allowed: true},
		{Host: "three.example.com", Allowed: false},
	}
	fullJSONL := encodeNetworkJSONL(hosts)
	clippedJSONL := cutTailJSONL(fullJSONL, 65)
	if len(clippedJSONL) > 65 {
		t.Fatalf("clipped JSONL exceeded budget: %d > 65", len(clippedJSONL))
	}
	for _, line := range bytes.Split(bytes.TrimRight(clippedJSONL, "\n"), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var h confine.EgressHost
		testutil.FailErr(t, "parse clipped JSONL line", json.Unmarshal(line, &h))
	}

	testutil.FailErr(t, "publish proc2 under aggregate budget", reg.Output.publishLiveOutput(ctx, proc2, false))
	st2 := readStatusJSON(t, filepath.Join(outDir, "jobs", proc2.Handle, "status.json"))
	if !st2.Capped || st2.Files["output.txt"].Bytes > 100 {
		t.Fatalf("expected proc2 capped to remaining <=100 bytes, got %+v", st2)
	}

	// Removing proc1 releases its budget so proc2 can publish uncapped.
	reg.jobs.remove("sess-cap", proc1.Handle)
	testutil.FailErr(t, "republish proc2 after proc1 removal", reg.Output.publishLiveOutput(ctx, proc2, false))
	st2After := readStatusJSON(t, filepath.Join(outDir, "jobs", proc2.Handle, "status.json"))
	if st2After.Capped || st2After.Files["output.txt"].Bytes != 120 {
		t.Fatalf("expected proc2 uncapped after proc1 budget released, got %+v", st2After)
	}
}

func TestLiveOutputVTCrossingEvictionAndSplitSecretTicks(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-vt": outDir}, maxBytes: 1 << 20}
	sentinel := "sk-live-a7tick99887766554433221100"
	reg := newTestLiveReg(64, sink, testProjectorWithLiterals(sentinel))

	// 1. PTY with OSC and DCS openers evicted before their payloads finish.
	ptyProc := &Process{
		Handle:              "pty-evict-vt",
		SessionID:           "sess-vt",
		ProjectID:           "proj-1",
		kind:                processKindPTY,
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(48)},
	}
	// Chunk 1 opens an OSC string (30 bytes); Chunk 2 continues OSC and closes with BEL + visible text.
	ptyProc.buffer.Append("stdout", []byte(strings.Repeat("x", 24)+"\x1b]0;osc-"))
	ptyProc.buffer.Append("stdout", []byte("hidden-payload-part1-"))
	ptyProc.buffer.Append("stdout", []byte("part2\x07VISIBLE_AFTER_OSC\n"))
	testutil.FailErr(t, "publish pty after OSC eviction", reg.Output.publishLiveOutput(ctx, ptyProc, false))

	termBytes, err := os.ReadFile(filepath.Join(outDir, "terminals", ptyProc.Handle, "terminal.txt"))
	testutil.FailErr(t, "read terminal.txt", err)
	if strings.Contains(string(termBytes), "hidden-payload") || strings.Contains(string(termBytes), "part2") {
		t.Fatalf("evicted OSC opener leaked payload into terminal.txt: %q", string(termBytes))
	}
	if !strings.Contains(string(termBytes), "VISIBLE_AFTER_OSC") {
		t.Fatalf("expected visible text after OSC terminator, got %q", string(termBytes))
	}

	// 2. Split synthetic secret across distinct publication ticks for BOTH job and PTY,
	// including near-complete split, benign neighbors, nonmatching prefix resolution,
	// and ring eviction across the split so tick1 + tick2 cannot reconstruct the secret.
	for _, tc := range []struct {
		name   string
		kind   string
		subdir string
		leaf   string
	}{
		{"job", processKindPipeline, "jobs", "output.txt"},
		{"pty", processKindPTY, "terminals", "terminal.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := &Process{
				Handle:              tc.name + "-split-tick",
				SessionID:           "sess-vt",
				ProjectID:           "proj-1",
				kind:                tc.kind,
				running:             true,
				processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
				processIOState:      processIOState{buffer: NewRingBuffer(48), originTool: "command"},
			}
			dataPath := filepath.Join(outDir, tc.subdir, proc.Handle, tc.leaf)
			statusPath := filepath.Join(outDir, tc.subdir, proc.Handle, "status.json")

			// Tick 0: benign neighbor + nonmatching prefix resolve safely and arrive.
			nonMatching := sentinel[:10] + "SAFE_OK\n"
			nearComplete := sentinel[:len(sentinel)-1]
			proc.buffer.Append("stdout", []byte("benign-before\n"+nonMatching))
			testutil.FailErr(t, "tick 0 benign+nonmatch", reg.Output.publishLiveOutput(ctx, proc, false))
			gen0Bytes, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen 0", err)
			if !strings.Contains(string(gen0Bytes), "benign-before\n") || !strings.Contains(string(gen0Bytes), nonMatching) {
				t.Fatalf("benign neighbor or nonmatching prefix missing in gen 0: %q", string(gen0Bytes))
			}

			// Tick 1: append near-complete sensitive fragment; tick 1 MUST withhold the fragment itself!
			proc.buffer.Append("stdout", []byte(nearComplete))
			reg.Output.publishStream(ctx, proc, "stdout", 0)
			testutil.FailErr(t, "tick 1 near-complete split", reg.Output.publishLiveOutput(ctx, proc, false))
			gen1Bytes, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen 1", err)
			if strings.Contains(string(gen1Bytes), nearComplete) || strings.Contains(string(gen1Bytes), sentinel[:14]) {
				t.Fatalf("tick 1 leaked sensitive fragment %q in %q", nearComplete, string(gen1Bytes))
			}
			stGen1 := readStatusJSON(t, statusPath)

			// Append final byte DIRECTLY (contiguous match, no padding between pieces),
			// then append benign trailing text to advance the ring head partway into
			// the match before tick 2 publication.
			proc.buffer.Append("stdout", []byte(sentinel[len(sentinel)-1:]))
			reg.Output.publishStream(ctx, proc, "stdout", 0)
			proc.buffer.Append("stdout", []byte(" benign-after-1\n"))
			reg.Output.publishStream(ctx, proc, "stdout", 0)
			proc.buffer.Append("stdout", []byte(" benign-after-2\n"))
			reg.Output.publishStream(ctx, proc, "stdout", 0)

			testutil.FailErr(t, "tick 2 after partial eviction", reg.Output.publishLiveOutput(ctx, proc, false))
			gen2Bytes, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen 2", err)
			combined := string(gen1Bytes) + string(gen2Bytes)
			if strings.Contains(combined, sentinel) || strings.Contains(combined, nearComplete) || strings.Contains(string(gen2Bytes), sentinel[len(sentinel)-8:]) {
				t.Fatalf("tick 1 + tick 2 snapshots leaked or reconstructed secret: gen1=%q gen2=%q", string(gen1Bytes), string(gen2Bytes))
			}
			if !strings.Contains(string(gen2Bytes), "benign-after-2\n") {
				t.Fatalf("tick 2 lost benign trailing text: %q", string(gen2Bytes))
			}
			stGen2 := readStatusJSON(t, statusPath)
			if !stGen2.Truncated || stGen2.EvictedBytes <= 0 {
				t.Fatalf("expected ring eviction across match, got %+v", stGen2)
			}
			if stGen2.Generation <= stGen1.Generation {
				t.Fatalf("expected generation to advance: %d <= %d", stGen2.Generation, stGen1.Generation)
			}
			verifyFileDigest(t, dataPath, stGen2.Files[tc.leaf], stGen2.Generation)

			// Finalize and verify retained representation also suppresses the secret.
			reg.jobs.mu.Lock()
			proc.running = false
			proc.hasExit = true
			proc.exitCode = 0
			proc.reason = TerminationExited
			proc.finishedAt = time.Now().UTC()
			reg.jobs.mu.Unlock()
			testutil.FailErr(t, "finalize split proc", reg.Output.finalizeLiveOutput(ctx, proc))
			sink.mu.Lock()
			lastRetained := sink.retained[len(sink.retained)-1]
			sink.mu.Unlock()
			for _, rf := range lastRetained.Files {
				if strings.Contains(string(rf.Content), sentinel) || strings.Contains(string(rf.Content), nearComplete) || strings.Contains(string(rf.Content), sentinel[len(sentinel)-8:]) {
					t.Fatalf("retained %s leaked secret: %q", rf.Leaf, string(rf.Content))
				}
			}

			// Completion WITHOUT eviction: tick 1 withholds near-complete prefix,
			// tick 2 completes contiguous secret and masks it with reference token.
			noEvict := &Process{
				Handle:              tc.name + "-split-noevict",
				SessionID:           "sess-vt",
				ProjectID:           "proj-1",
				kind:                tc.kind,
				running:             true,
				processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
				processIOState:      processIOState{buffer: NewRingBuffer(1024), originTool: "command"},
			}
			noEvictPath := filepath.Join(outDir, tc.subdir, noEvict.Handle, tc.leaf)
			noEvict.buffer.Append("stdout", []byte("head "+nearComplete))
			testutil.FailErr(t, "no-evict tick 1", reg.Output.publishLiveOutput(ctx, noEvict, false))
			ne1, err := os.ReadFile(noEvictPath)
			testutil.FailErr(t, "read no-evict tick 1", err)
			if string(ne1) != "head " {
				t.Fatalf("no-evict tick 1 = %q, want %q", string(ne1), "head ")
			}
			noEvict.buffer.Append("stdout", []byte(sentinel[len(sentinel)-1:]+" tail\n"))
			testutil.FailErr(t, "no-evict tick 2", reg.Output.publishLiveOutput(ctx, noEvict, false))
			ne2, err := os.ReadFile(noEvictPath)
			testutil.FailErr(t, "read no-evict tick 2", err)
			if strings.Contains(string(ne2), sentinel) || !strings.Contains(string(ne2), "head ") || !strings.Contains(string(ne2), " tail\n") {
				t.Fatalf("no-evict tick 2 unexpected content: %q", string(ne2))
			}
		})
	}
}

func TestLiveOutputOverlappingBudgetReservation(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	const sessionCap int64 = 160
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-overlap": outDir}, maxBytes: sessionCap}
	reg := newTestLiveReg(4096, sink, testProjectorWithLiterals())

	proc1 := &Process{
		Handle:              "job-ov-1",
		SessionID:           "sess-overlap",
		ProjectID:           "proj-1",
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(4096)},
	}
	proc2 := &Process{
		Handle:              "job-ov-2",
		SessionID:           "sess-overlap",
		ProjectID:           "proj-1",
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(4096)},
	}
	proc1.buffer.Append("stdout", []byte(strings.Repeat("1", 100)))
	proc2.buffer.Append("stdout", []byte(strings.Repeat("2", 100)))

	// Hold proc1 right after atomic budget reservation and before file writes while proc2 publishes.
	entered := make(chan struct{})
	release := make(chan struct{})
	proc1.liveOut.testBeforeWriteHook = func() {
		close(entered)
		<-release
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		testutil.FailErr(t, "publish proc1", reg.Output.publishLiveOutput(ctx, proc1, false))
	}()
	<-entered
	testutil.FailErr(t, "publish proc2 concurrently", reg.Output.publishLiveOutput(ctx, proc2, false))
	close(release)
	wg.Wait()

	st1 := readStatusJSON(t, filepath.Join(outDir, "jobs", proc1.Handle, "status.json"))
	st2 := readStatusJSON(t, filepath.Join(outDir, "jobs", proc2.Handle, "status.json"))
	totalOnDisk := st1.Files["output.txt"].Bytes + st2.Files["output.txt"].Bytes
	if totalOnDisk > sessionCap {
		t.Fatalf("overlapping writers overcommitted session cap: %d > %d (p1=%d, p2=%d)", totalOnDisk, sessionCap, st1.Files["output.txt"].Bytes, st2.Files["output.txt"].Bytes)
	}
	if !st2.Capped {
		t.Fatalf("expected overlapping second writer to be capped, got %+v", st2)
	}
}

func TestLiveOutputMidPublicationDisposalFencesWritesAndBudget(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-disp": outDir}, maxBytes: 1024}
	reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())

	proc := &Process{
		Handle:              "job-mid-disp",
		SessionID:           "sess-disp",
		ProjectID:           "proj-1",
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(1024)},
	}
	reg.jobs.mu.Lock()
	reg.jobs.sessions["sess-disp"] = map[string]*Process{proc.Handle: proc}
	reg.jobs.mu.Unlock()
	proc.buffer.Append("stdout", []byte("should not be written after disposal"))

	entered := make(chan struct{})
	release := make(chan struct{})
	stopWaiting := make(chan struct{})
	proc.liveOut.testBeforeWriteHook = func() {
		close(entered)
		<-release
	}
	proc.liveOut.testOnStopWaitHook = func() {
		close(stopWaiting)
	}

	pubDone := make(chan struct{})
	go func() {
		defer close(pubDone)
		_ = reg.Output.publishLiveOutput(ctx, proc, false)
	}()
	<-entered

	// Start removal mid-publication; stop() must drain pubMu before returning.
	removeDone := make(chan struct{})
	go func() {
		defer close(removeDone)
		reg.jobs.remove("sess-disp", proc.Handle)
	}()

	// Wait deterministically until remove has entered stop() and is about to block on pubMu.
	<-stopWaiting
	select {
	case <-removeDone:
		t.Fatal("remove returned before in-flight publish drained pubMu")
	default:
	}

	close(release)
	<-pubDone
	<-removeDone

	if _, err := os.Stat(filepath.Join(outDir, "jobs", proc.Handle, "status.json")); !os.IsNotExist(err) {
		t.Fatalf("expected fenced disposal to prevent status.json creation, stat err = %v", err)
	}
	if got := sessionLiveBudgetTotalForTest(reg.Output, "sess-disp"); got != 0 {
		t.Fatalf("expected zero session live budget after mid-publication disposal, got %d", got)
	}
}

func TestLiveOutputDisposeSessionJoinsPublisherAndBudget(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-dispose": outDir}, maxBytes: 1024}
	reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())

	done := make(chan struct{})
	close(done) // proc.done already closed; DisposeSession must still drain in-flight pubMu!
	proc := &Process{
		Handle:              "job-sess-disp",
		SessionID:           "sess-dispose",
		ProjectID:           "proj-1",
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: done},
		processIOState:      processIOState{buffer: NewRingBuffer(1024)},
	}
	reg.jobs.mu.Lock()
	reg.jobs.sessions["sess-dispose"] = map[string]*Process{proc.Handle: proc}
	reg.jobs.mu.Unlock()
	proc.buffer.Append("stdout", []byte("in-flight during DisposeSession"))

	entered := make(chan struct{})
	release := make(chan struct{})
	stopWaiting := make(chan struct{})
	proc.liveOut.testBeforeWriteHook = func() {
		close(entered)
		<-release
	}
	proc.liveOut.testOnStopWaitHook = func() {
		close(stopWaiting)
	}

	pubDone := make(chan struct{})
	go func() {
		defer close(pubDone)
		_ = reg.Output.publishLiveOutput(ctx, proc, false)
	}()
	<-entered

	disposeDone := make(chan struct{})
	var disposeErr error
	go func() {
		defer close(disposeDone)
		disposeErr = reg.Lifecycle.DisposeSession(ctx, "sess-dispose", TerminationStoppedByUser)
	}()

	<-stopWaiting
	select {
	case <-disposeDone:
		t.Fatal("DisposeSession returned before in-flight publish drained pubMu")
	default:
	}

	close(release)
	<-pubDone
	<-disposeDone
	testutil.FailErr(t, "DisposeSession", disposeErr)

	if got := sessionLiveBudgetTotalForTest(reg.Output, "sess-dispose"); got != 0 {
		t.Fatalf("expected zero session live budget after DisposeSession, got %d", got)
	}
}

func TestLiveOutputMixedGenerationFailureAndOverlappingBudget(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	const sessionCap int64 = 240
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-mix": outDir}, maxBytes: sessionCap}
	reg := newTestLiveReg(4096, sink, testProjectorWithLiterals())

	var netMu sync.Mutex
	hosts := []confine.EgressHost{
		{Host: "alpha.example.com", Allowed: true},
		{Host: "beta.example.com", Allowed: false},
	}
	proc1 := &Process{
		Handle:              "job-mix-1",
		SessionID:           "sess-mix",
		ProjectID:           "proj-1",
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(4096)},
		processConfinementState: processConfinementState{
			facts: confine.SpawnFacts{
				Network: func() []confine.EgressHost {
					netMu.Lock()
					defer netMu.Unlock()
					return append([]confine.EgressHost(nil), hosts...)
				},
			},
		},
	}
	proc2 := &Process{
		Handle:              "job-mix-2",
		SessionID:           "sess-mix",
		ProjectID:           "proj-1",
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(4096)},
	}

	// Gen 1 on proc1: nonempty output.txt (20 bytes) AND nonempty network.jsonl (~80+ bytes).
	proc1.buffer.Append("stdout", []byte(strings.Repeat("a", 20)))
	testutil.FailErr(t, "gen1 proc1", reg.Output.publishLiveOutput(ctx, proc1, false))
	p1NetGen1, err := os.Stat(filepath.Join(outDir, "jobs", proc1.Handle, "network.jsonl"))
	testutil.FailErr(t, "stat proc1 gen1 network.jsonl", err)
	if p1NetGen1.Size() == 0 {
		t.Fatal("expected nonempty prior network.jsonl on gen1")
	}

	// Gen 2 on proc1: output.txt grows to 80 bytes (succeeds), while network.jsonl
	// tries to shrink/replace and FAILS. Pause before write so proc2 overlaps concurrently.
	proc1.buffer.Append("stdout", []byte(strings.Repeat("b", 60)))
	netMu.Lock()
	hosts = nil
	netMu.Unlock()

	entered := make(chan struct{})
	release := make(chan struct{})
	proc1.liveOut.testBeforeWriteHook = func() {
		close(entered)
		<-release
	}
	proc1.liveOut.testWriteFileHook = func(leaf string) error {
		if leaf == "network.jsonl" {
			return errors.New("injected second-file failure")
		}
		return nil
	}

	p1Done := make(chan error, 1)
	go func() {
		p1Done <- reg.Output.publishLiveOutput(ctx, proc1, false)
	}()
	<-entered

	// Active competing writer proc2 publishes while proc1 holds its peak reservation.
	proc2.buffer.Append("stdout", []byte(strings.Repeat("c", 160)))
	testutil.FailErr(t, "publish competing proc2", reg.Output.publishLiveOutput(ctx, proc2, false))

	close(release)
	if err := <-p1Done; err == nil {
		t.Fatal("expected error from injected network.jsonl failure")
	}
	proc1.liveOut.testBeforeWriteHook = nil
	proc1.liveOut.testWriteFileHook = nil

	// Verify zero-headroom peak bound: old output=10 + network=90 under cap=100
	// must NOT allow output to grow to 90 while network=90 is still on disk.
	oldLeaves := map[string]int64{"output.txt": 10, "network.jsonl": 90}
	zeroHeadroomFiles := []LiveEndedFile{
		{Leaf: "output.txt", Content: bytes.Repeat([]byte("X"), 90)},
		{Leaf: "network.jsonl", Content: nil},
	}
	clipDataFilesToPeakBudget(oldLeaves, zeroHeadroomFiles, 100)
	if peak := peakBytes(oldLeaves, zeroHeadroomFiles); peak > 100 {
		t.Fatalf("zero-headroom peak exceeded cap 100: peak=%d (out=%d, net=%d)", peak, len(zeroHeadroomFiles[0].Content), len(zeroHeadroomFiles[1].Content))
	}

	// Verify ACTUAL on-disk sizes across ALL leaves of both handles respect sessionCap,
	// and charged budget matches actual on-disk bytes with zero leftover temp staging files.
	p1OutInfo, err := os.Stat(filepath.Join(outDir, "jobs", proc1.Handle, "output.txt"))
	testutil.FailErr(t, "stat proc1 output.txt", err)
	p1NetInfo, err := os.Stat(filepath.Join(outDir, "jobs", proc1.Handle, "network.jsonl"))
	testutil.FailErr(t, "stat proc1 network.jsonl", err)
	p2OutInfo, err := os.Stat(filepath.Join(outDir, "jobs", proc2.Handle, "output.txt"))
	testutil.FailErr(t, "stat proc2 output.txt", err)
	p2NetInfo, err := os.Stat(filepath.Join(outDir, "jobs", proc2.Handle, "network.jsonl"))
	testutil.FailErr(t, "stat proc2 network.jsonl", err)

	totalOnDisk := p1OutInfo.Size() + p1NetInfo.Size() + p2OutInfo.Size() + p2NetInfo.Size()
	if totalOnDisk > sessionCap {
		t.Fatalf("actual on-disk bytes across all leaves exceeded sessionCap: %d > %d (p1Out=%d p1Net=%d p2Out=%d p2Net=%d)",
			totalOnDisk, sessionCap, p1OutInfo.Size(), p1NetInfo.Size(), p2OutInfo.Size(), p2NetInfo.Size())
	}
	if charged := sessionLiveBudgetTotalForTest(reg.Output, "sess-mix"); charged != totalOnDisk {
		t.Fatalf("charged budget = %d, want exact on-disk total %d", charged, totalOnDisk)
	}
	// Verify no orphaned temporary staging files remain in either job directory.
	for _, h := range []string{proc1.Handle, proc2.Handle} {
		entries, err := os.ReadDir(filepath.Join(outDir, "jobs", h))
		testutil.FailErr(t, "readdir job dir", err)
		for _, e := range entries {
			if e.Name() != "output.txt" && e.Name() != "network.jsonl" && e.Name() != "status.json" {
				t.Fatalf("unexpected leftover staging file in %s: %s", h, e.Name())
			}
		}
	}
}

func sessionLiveBudgetTotalForTest(o *Output, sessionID string) int64 {
	o.liveBudgetMu.Lock()
	defer o.liveBudgetMu.Unlock()
	var total int64
	for _, entry := range o.liveBudget[sessionID] {
		total += entry.total()
	}
	return total
}
