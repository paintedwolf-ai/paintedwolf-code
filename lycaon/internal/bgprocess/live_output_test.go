package bgprocess

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

type testLiveOutputSink struct {
	mu        sync.Mutex
	dirs      map[string]string
	retained  []LiveEndedRetention
	retainErr error
	// maxBytes bounds the data of all running jobs; 0 leaves it unbounded.
	maxBytes int64
	running  map[string]int64
	ended    []string
	// beforeEnd runs before the files of a job that left are taken over.
	beforeEnd func()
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
	delete(s.running, req.HostID)
	return nil
}

func (s *testLiveOutputSink) ReserveLiveFiles(_ context.Context, files LiveFiles, want int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := want - liveStatusRoom
	if s.maxBytes > 0 {
		free := s.maxBytes
		for handle, held := range s.running {
			if handle != files.HostID {
				free -= held
			}
		}
		data = max(0, min(data, free))
	}
	s.setRunning(files.HostID, data)
	return data + liveStatusRoom, nil
}

func (s *testLiveOutputSink) SettleLiveFiles(files LiveFiles, held int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held == 0 {
		delete(s.running, files.HostID)
		return
	}
	s.setRunning(files.HostID, held-liveStatusRoom)
}

func (s *testLiveOutputSink) EndLiveFiles(_ context.Context, files LiveFiles, _ TerminationReason) error {
	if s.beforeEnd != nil {
		s.beforeEnd()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, files.HostID)
	s.ended = append(s.ended, files.HostID)
	return nil
}

func (s *testLiveOutputSink) setRunning(handle string, data int64) {
	if s.running == nil {
		s.running = map[string]int64{}
	}
	s.running[handle] = data
}

// runningData is the room running jobs hold for data, without their status.
func (s *testLiveOutputSink) runningData() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for _, held := range s.running {
		total += held
	}
	return total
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

	// Removing proc1 hands over its files so proc2 can publish uncapped.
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

// A finished job hands its room over with its final files, and a job that was
// never finished hands over what it had written.
func TestLiveOutputRoomPassesOnWithTheFiles(t *testing.T) {
	ctx := t.Context()
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess-b": outDir}, maxBytes: 40}
	reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())
	proc := newLiveTestProcess("job-finished", "sess-b", processKindPipeline, 1024)
	registerLiveTestProcess(reg, proc)
	proc.buffer.Append("stdout", []byte(strings.Repeat("x", 80)))
	testutil.FailErr(t, "publish live", reg.Output.publishLiveOutput(ctx, proc, false))
	if got := sink.runningData(); got != 40 {
		t.Fatalf("running data = %d, want the 40 bytes that fit", got)
	}
	markLiveTestProcessExited(reg, proc)
	testutil.FailErr(t, "finalize", reg.Output.finalizeLiveOutput(ctx, proc))
	if got := sink.runningData(); got != 0 {
		t.Fatalf("running data after final files = %d, want 0", got)
	}
	reg.jobs.remove("sess-b", proc.Handle)

	left := newLiveTestProcess("job-left", "sess-b", processKindPipeline, 1024)
	registerLiveTestProcess(reg, left)
	left.buffer.Append("stdout", []byte("hello"))
	testutil.FailErr(t, "publish live", reg.Output.publishLiveOutput(ctx, left, false))
	reg.jobs.remove("sess-b", left.Handle)
	if got := sink.runningData(); got != 0 || !slices.Equal(sink.ended, []string{left.Handle}) {
		t.Fatalf("running data %d, handed over %v, want 0 and only %s", got, sink.ended, left.Handle)
	}
}

// The registry forgets the oldest finished jobs, but never one whose final
// files are still being written.
func TestPruneWaitsForFinalFiles(t *testing.T) {
	sink := &testLiveOutputSink{dirs: map[string]string{"sess": t.TempDir()}}
	reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())
	reg.jobs.maxRecent = 1
	writing := newLiveTestProcess("job-writing", "sess", processKindPipeline, 1024)
	writing.buffer.Append("stdout", []byte("last words\n"))
	registerLiveTestProcess(reg, writing)
	markLiveTestProcessExited(reg, writing)

	entered, release := make(chan struct{}), make(chan struct{})
	writing.liveOut.testBeforeWriteHook = func() {
		close(entered)
		<-release
	}
	published := make(chan struct{})
	go func() {
		defer close(published)
		reg.Output.publishTerminal(t.Context(), writing)
	}()
	<-entered
	for _, handle := range []string{"job-2", "job-3"} {
		later := newLiveTestProcess(handle, "sess", processKindPipeline, 1024)
		registerLiveTestProcess(reg, later)
		markLiveTestProcessExited(reg, later)
		reg.Output.publishTerminal(t.Context(), later)
	}
	close(release)
	<-published

	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, req := range sink.retained {
		if req.HostID == writing.Handle && slices.ContainsFunc(req.Files, func(f LiveEndedFile) bool {
			return f.Leaf == "output.txt" && string(f.Content) == "last words\n"
		}) {
			return
		}
	}
	t.Fatalf("the job's final files were not retained: %+v", sink.retained)
}

// Closing the registry or deleting the chat is not finished while the files of
// a forgotten job are still being handed over.
func TestDisposalJoinsForgottenJobs(t *testing.T) {
	for name, dispose := range map[string]func(context.Context, *Registry) error{
		"registry": func(ctx context.Context, reg *Registry) error { return reg.Lifecycle.Close(ctx) },
		"chat": func(ctx context.Context, reg *Registry) error {
			return reg.Lifecycle.DisposeSession(ctx, "sess", TerminationChatDeleted)
		},
	} {
		t.Run(name, func(t *testing.T) {
			handOver := make(chan struct{})
			sink := &testLiveOutputSink{dirs: map[string]string{"sess": t.TempDir()}, beforeEnd: func() { <-handOver }}
			reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())
			proc := newLiveTestProcess("job-forgotten", "sess", processKindPipeline, 1024)
			registerLiveTestProcess(reg, proc)
			proc.buffer.Append("stdout", []byte("hello"))
			testutil.FailErr(t, "publish live", reg.Output.publishLiveOutput(t.Context(), proc, false))
			markLiveTestProcessExited(reg, proc)
			reg.jobs.mu.Lock()
			proc.terminalFilesSettled = true
			reg.jobs.maxRecent = 0
			reg.jobs.pruneCompletedLocked("sess")
			reg.jobs.mu.Unlock()

			ended, cancel := context.WithCancel(t.Context())
			cancel()
			if err := dispose(ended, reg); !errors.Is(err, context.Canceled) {
				t.Errorf("disposal during the hand-over = %v, want it to wait until its caller leaves", err)
			}
			close(handOver)
			testutil.FailErr(t, "dispose", dispose(t.Context(), reg))
			sink.mu.Lock()
			defer sink.mu.Unlock()
			if !slices.Equal(sink.ended, []string{proc.Handle}) {
				t.Fatalf("handed over %v when disposal ended, want %s", sink.ended, proc.Handle)
			}
		})
	}
}

// The call that started a job may end while the job is handed to the session;
// its output is screened and kept all the same.
func TestPromoteAfterCallEndedKeepsOutput(t *testing.T) {
	outDir := t.TempDir()
	sink := &testLiveOutputSink{dirs: map[string]string{"sess": outDir}}
	reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())
	proc := newLiveTestProcess("job-promoted", "sess", processKindPipeline, 1024)
	proc.silent = true
	proc.buffer.Append("stdout", []byte("result\n"))
	registerLiveTestProcess(reg, proc)
	markLiveTestProcessExited(reg, proc)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	testutil.FailErr(t, "promote", reg.Output.Promote(ctx, "sess", proc.Handle))
	dir := filepath.Join(outDir, "jobs", proc.Handle)
	body, err := os.ReadFile(filepath.Join(dir, "output.txt"))
	testutil.FailErr(t, "read output", err)
	if status := readStatusJSON(t, filepath.Join(dir, "status.json")); string(body) != "result\n" || status.ScreeningUnavailable {
		t.Fatalf("output %q, status %+v", body, status)
	}
}

// Whatever a job reports, its status fits the room kept for it.
func TestLiveStatusFitsItsRoom(t *testing.T) {
	files := map[string]LiveOutputFileMeta{}
	for _, leaf := range LiveDataLeaves(scratch.JobOutputsSubdir) {
		files[leaf] = LiveOutputFileMeta{Path: "@output/" + strings.Repeat("p", 255), SHA256: strings.Repeat("f", 64), Bytes: math.MaxInt64, Generation: math.MaxUint64, Truncated: true}
	}
	id, stamp, end, code := strings.Repeat("i", 255), strings.Repeat("9", 40), int64(math.MaxInt64), math.MinInt
	_, err := encodeLiveStatus(LiveOutputStatus{
		SchemaVersion: liveOutputSchemaVersion, Kind: "terminal", Handle: id, SessionID: id, Generation: math.MaxUint64, State: "ended",
		Interrupted: true, FinalizationIncomplete: true, RetentionDiagnostic: diagFinalizationFailed, ExitCode: &code, TerminationReason: id,
		ExecFailure:     boundedFailure(&hostcmd.ExecFailure{Kind: hostcmd.ExecFailureRedirectCommit, Detail: strings.Repeat("\x01", 1<<20)}),
		ProgramStopCode: id, BoundaryRefusal: id, SandboxRefusalCount: math.MaxInt, Truncated: true, EvictedBytes: end, ScreeningUnavailable: true,
		Capped: true, CursorStart: end, CursorEnd: end, VisibleEnd: &end, HeldSuffixBytes: end, HasOutput: true,
		LastActivityAt: stamp, StartedAt: stamp, FinishedAt: stamp, Files: files,
	})
	testutil.FailErr(t, "encode the longest status", err)
}
