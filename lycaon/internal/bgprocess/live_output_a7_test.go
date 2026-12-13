package bgprocess

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

type testLiveOutputSink struct {
	mu       sync.Mutex
	dirs     map[string]string
	retained []LiveEndedRetention
	maxBytes int64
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
	liveOut, _ := StripVT("hello\x1b[31", false)
	if liveOut != "hello" {
		t.Fatalf("live partial ESC = %q, want %q", liveOut, "hello")
	}
	eofOut, _ := StripVT("hello\x1b[31", true)
	if eofOut != "hello" {
		t.Fatalf("eof partial ESC = %q, want %q", eofOut, "hello")
	}

	// Stray UTF-8 continuation bytes at the start (e.g. after ring-buffer eviction) are dropped cleanly.
	evicted, _ := StripVT("\x80\x81clean", true)
	if evicted != "clean" {
		t.Fatalf("stray continuation strip = %q, want %q", evicted, "clean")
	}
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
	matcher := secretmatch.NewWithLiterals([]string{sentinel})
	projector := captureprojection.New(matcher, nil)

	reg := NewRegistry(Config{RingBufferBytes: 1024}, Hooks{Projector: projector})
	reg.SetLiveOutputSink(sink)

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
	endWait := reg.BeginPersonWait("sess-1", proc.Handle)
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
	reg := NewRegistry(Config{RingBufferBytes: 1024}, Hooks{Projector: nil})
	reg.SetLiveOutputSink(sink)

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
	projector := captureprojection.New(secretmatch.NewWithLiterals(nil), nil)
	reg := NewRegistry(Config{RingBufferBytes: 256}, Hooks{Projector: projector})
	reg.SetLiveOutputSink(sink)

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
