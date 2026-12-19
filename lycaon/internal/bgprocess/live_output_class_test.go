package bgprocess

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// liveTestKind is one process kind with the live directory and data leaves its
// publication writes; screened names the leaf that carries process output.
type liveTestKind struct {
	name     string
	kind     string
	subdir   string
	leaves   []string
	screened string
}

var liveTestKinds = []liveTestKind{
	{"pipeline job", processKindPipeline, "jobs", []string{"output.txt", "network.jsonl"}, "output.txt"},
	{"program job", processKindProgram, "jobs", []string{"output.txt", "network.jsonl"}, "output.txt"},
	{"terminal", processKindPTY, "terminals", []string{"terminal.txt"}, "terminal.txt"},
}

func newLiveTestProcess(handle, sessionID, kind string, ringBytes int) *Process {
	return &Process{
		Handle:              handle,
		SessionID:           sessionID,
		ProjectID:           "proj-1",
		kind:                kind,
		running:             true,
		processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
		processIOState:      processIOState{buffer: NewRingBuffer(ringBytes), originTool: "command"},
	}
}

func registerLiveTestProcess(reg *Registry, proc *Process) {
	reg.jobs.mu.Lock()
	defer reg.jobs.mu.Unlock()
	if reg.jobs.sessions[proc.SessionID] == nil {
		reg.jobs.sessions[proc.SessionID] = map[string]*Process{}
	}
	reg.jobs.sessions[proc.SessionID][proc.Handle] = proc
}

func markLiveTestProcessExited(reg *Registry, proc *Process) {
	reg.jobs.mu.Lock()
	defer reg.jobs.mu.Unlock()
	proc.running = false
	proc.hasExit = true
	proc.exitCode = 0
	proc.reason = TerminationExited
	proc.finishedAt = time.Now().UTC()
}

// fileSizeOrZero reports a published leaf's size, zero when it was never written.
func fileSizeOrZero(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	testutil.FailErr(t, "stat "+path, err)
	return info.Size()
}

// Without screening, no process output reaches any published or retained file,
// for every process kind, live and at finalization.
func TestLiveOutputScreeningUnavailablePublishesNoRawBytesForEveryKind(t *testing.T) {
	const raw = "SENSITIVE_UNSCREENED_RAW_BYTES"
	for _, kind := range liveTestKinds {
		for _, finalize := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/finalize=%v", kind.name, finalize), func(t *testing.T) {
				outDir := t.TempDir()
				sink := &testLiveOutputSink{dirs: map[string]string{"sess": outDir}, maxBytes: 1 << 20}
				reg := newTestLiveReg(1024, sink, nil)
				proc := newLiveTestProcess("h-unscreened", "sess", kind.kind, 1024)
				registerLiveTestProcess(reg, proc)
				proc.buffer.Append("stdout", []byte("before "+raw+"\n"))
				proc.buffer.Append("stderr", []byte(raw+" after\n"))
				if finalize {
					markLiveTestProcessExited(reg, proc)
					testutil.FailErr(t, "finalize", reg.Output.finalizeLiveOutput(t.Context(), proc))
				} else {
					testutil.FailErr(t, "publish", reg.Output.publishLiveOutput(t.Context(), proc, false))
				}
				dir := filepath.Join(outDir, kind.subdir, proc.Handle)
				st := readStatusJSON(t, filepath.Join(dir, "status.json"))
				if !st.ScreeningUnavailable {
					t.Fatalf("status does not report unavailable screening: %+v", st)
				}
				for _, leaf := range kind.leaves {
					if _, ok := st.Files[leaf]; !ok {
						t.Fatalf("status omits published %s: %+v", leaf, st.Files)
					}
				}
				if data, err := os.ReadFile(filepath.Join(dir, kind.screened)); err != nil || len(data) != 0 || st.Files[kind.screened].Bytes != 0 {
					t.Fatalf("%s = %q (err %v, meta %+v), want empty", kind.screened, data, err, st.Files[kind.screened])
				}
				entries, err := os.ReadDir(dir)
				testutil.FailErr(t, "read live dir", err)
				for _, e := range entries {
					data, err := os.ReadFile(filepath.Join(dir, e.Name()))
					testutil.FailErr(t, "read "+e.Name(), err)
					if strings.Contains(string(data), raw) {
						t.Fatalf("%s carries unscreened bytes: %q", e.Name(), data)
					}
				}
				sink.mu.Lock()
				defer sink.mu.Unlock()
				if finalize != (len(sink.retained) == 1) {
					t.Fatalf("retained %d views, finalize=%v", len(sink.retained), finalize)
				}
				for _, ret := range sink.retained {
					for _, f := range ret.Files {
						if strings.Contains(string(f.Content), raw) || (f.Leaf == kind.screened && (len(f.Content) != 0 || f.Complete)) {
							t.Fatalf("retained %s = %q complete=%v", f.Leaf, f.Content, f.Complete)
						}
					}
				}
			})
		}
	}
}

type liveTestChunk struct{ stream, text string }

// ringOracle replays RingBuffer eviction: before each append, whole chunks
// leave the head while the retained total exceeds the ring.
func ringOracle(ring int, chunks []liveTestChunk) (retained string, evicted, total int64) {
	var kept []string
	held := 0
	for _, c := range chunks {
		for held > ring && len(kept) > 0 {
			held -= len(kept[0])
			evicted += int64(len(kept[0]))
			kept = kept[1:]
		}
		kept = append(kept, c.text)
		held += len(c.text)
		total += int64(len(c.text))
	}
	return strings.Join(kept, ""), evicted, total
}

func liveTestChunkPatterns() map[string][]liveTestChunk {
	patterns := map[string][]liveTestChunk{}
	var lines, mixed, oversized, fits []liveTestChunk
	for i := range 12 {
		lines = append(lines, liveTestChunk{"stdout", fmt.Sprintf("line-%02d\n", i)})
		stream := []string{"stdout", "stderr"}[i%2]
		mixed = append(mixed, liveTestChunk{stream, strings.Repeat(string(rune('a'+i)), i*7%23+1)})
	}
	for i := range 4 {
		oversized = append(oversized, liveTestChunk{"stdout", fmt.Sprintf("old-%d\n", i)})
	}
	oversized = append(oversized, liveTestChunk{"stderr", strings.Repeat("Z", 200) + "END\n"})
	fits = []liveTestChunk{{"stdout", "a\n"}, {"stderr", "b\n"}}
	patterns["lines"], patterns["mixed streams"], patterns["oversized newest"], patterns["fits"] = lines, mixed, oversized, fits
	return patterns
}

// Over ring sizes, chunk patterns and session caps, the published output is
// exactly the newest retained suffix and status reports eviction, truncation
// and capping as they happened.
func TestLiveOutputRingEvictionKeepsNewestSuffixOverRingsPatternsAndCaps(t *testing.T) {
	for name, chunks := range liveTestChunkPatterns() {
		for _, ring := range []int{32, 64, 256} {
			for _, sessionCap := range []int64{0, 16, 100} {
				t.Run(fmt.Sprintf("%s/ring=%d/cap=%d", name, ring, sessionCap), func(t *testing.T) {
					outDir := t.TempDir()
					sink := &testLiveOutputSink{dirs: map[string]string{"sess": outDir}, maxBytes: sessionCap}
					reg := newTestLiveReg(ring, sink, testProjectorWithLiterals())
					proc := newLiveTestProcess("h-ring", "sess", processKindPipeline, ring)
					registerLiveTestProcess(reg, proc)
					for _, c := range chunks {
						proc.buffer.Append(c.stream, []byte(c.text))
					}
					testutil.FailErr(t, "publish", reg.Output.publishLiveOutput(t.Context(), proc, false))

					want, evicted, total := ringOracle(ring, chunks)
					capped := sessionCap > 0 && int64(len(want)) > sessionCap
					if capped {
						want = want[int64(len(want))-sessionCap:]
					}
					dir := filepath.Join(outDir, "jobs", proc.Handle)
					got, err := os.ReadFile(filepath.Join(dir, "output.txt"))
					testutil.FailErr(t, "read output.txt", err)
					if string(got) != want {
						t.Fatalf("output.txt = %q, want newest suffix %q", got, want)
					}
					st := readStatusJSON(t, filepath.Join(dir, "status.json"))
					if st.EvictedBytes != evicted || st.CursorStart != evicted || st.CursorEnd != total ||
						st.Capped != capped || st.Truncated != (evicted > 0 || capped) {
						t.Fatalf("status %+v, want evicted=%d end=%d capped=%v", st, evicted, total, capped)
					}
					verifyFileDigest(t, filepath.Join(dir, "output.txt"), st.Files["output.txt"], st.Generation)
				})
			}
		}
	}
}

// Disposal by handle removal or session disposal, arriving before publication
// or while it is held at each of its stages, returns only after the publisher
// finishes, never exposes status.json, releases the session budget and
// withdraws the output path.
func TestLiveOutputDisposalFencesEveryPublicationStage(t *testing.T) {
	disposals := map[string]func(*Registry, *Process) error{
		"remove handle": func(reg *Registry, proc *Process) error {
			reg.jobs.remove(proc.SessionID, proc.Handle)
			return nil
		},
		"dispose session": func(reg *Registry, proc *Process) error {
			return reg.Lifecycle.DisposeSession(context.Background(), proc.SessionID, TerminationStoppedByUser)
		},
	}
	for name, dispose := range disposals {
		for _, stage := range []string{"before publication", "after reservation", "output.txt", "network.jsonl"} {
			t.Run(name+"/"+stage, func(t *testing.T) {
				outDir := t.TempDir()
				sink := &testLiveOutputSink{dirs: map[string]string{"sess": outDir}, maxBytes: 1024}
				reg := newTestLiveReg(1024, sink, testProjectorWithLiterals())
				proc := newLiveTestProcess("h-dispose", "sess", processKindPipeline, 1024)
				close(proc.done)
				registerLiveTestProcess(reg, proc)
				proc.buffer.Append("stdout", []byte("output during disposal\n"))

				entered, release, stopWaiting := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var stopOnce sync.Once
				proc.liveOut.testOnStopWaitHook = func() { stopOnce.Do(func() { close(stopWaiting) }) }
				hold := func() {
					close(entered)
					<-release
				}
				switch stage {
				case "after reservation":
					proc.liveOut.testBeforeWriteHook = hold
				case "output.txt", "network.jsonl":
					proc.liveOut.testWriteFileHook = func(leaf string) error {
						if leaf == stage {
							hold()
						}
						return nil
					}
				}

				if stage == "before publication" {
					testutil.FailErr(t, "dispose", dispose(reg, proc))
					testutil.FailErr(t, "publish after disposal", reg.Output.publishLiveOutput(t.Context(), proc, false))
				} else {
					pubDone := make(chan error, 1)
					go func() { pubDone <- reg.Output.publishLiveOutput(t.Context(), proc, false) }()
					<-entered
					disposeDone := make(chan error, 1)
					go func() { disposeDone <- dispose(reg, proc) }()
					<-stopWaiting
					select {
					case <-disposeDone:
						t.Fatal("disposal returned while a publication was in flight")
					default:
					}
					close(release)
					testutil.FailErr(t, "fenced publish", <-pubDone)
					testutil.FailErr(t, "dispose", <-disposeDone)
				}

				if _, err := os.Stat(filepath.Join(outDir, "jobs", proc.Handle, "status.json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("status.json exposed after disposal (stat err %v)", err)
				}
				if got := sessionLiveBudgetTotalForTest(reg.Output, "sess"); got != 0 {
					t.Fatalf("session live budget %d after disposal, want 0", got)
				}
				if path, ok := reg.OutputPathForHandle("sess", proc.Handle); ok {
					t.Fatalf("disposed handle still offers %q", path)
				}
			})
		}
	}
}

// With a held writer overlapping a competing handle, over first and later
// generations and an injected failure at each data leaf, bytes on disk stay
// within the session cap, the charged budget equals them and no staging file
// is left behind.
func TestLiveOutputPeakBudgetHoldsAcrossOverlapsAndLeafFailures(t *testing.T) {
	const sessionCap int64 = 240
	for _, laterGeneration := range []bool{false, true} {
		for _, failLeaf := range []string{"", "output.txt", "network.jsonl"} {
			for _, competing := range []int{20, 160} {
				t.Run(fmt.Sprintf("later=%v/fail=%q/competing=%d", laterGeneration, failLeaf, competing), func(t *testing.T) {
					outDir := t.TempDir()
					sink := &testLiveOutputSink{dirs: map[string]string{"sess": outDir}, maxBytes: sessionCap}
					reg := newTestLiveReg(4096, sink, testProjectorWithLiterals())
					var netMu sync.Mutex
					hosts := []confine.EgressHost{{Host: "alpha.example.com", Allowed: true}, {Host: "beta.example.com", Allowed: false}}
					p1 := newLiveTestProcess("h-held", "sess", processKindPipeline, 4096)
					p1.facts = confine.SpawnFacts{Network: func() []confine.EgressHost {
						netMu.Lock()
						defer netMu.Unlock()
						return append([]confine.EgressHost(nil), hosts...)
					}}
					p2 := newLiveTestProcess("h-competing", "sess", processKindPipeline, 4096)
					registerLiveTestProcess(reg, p1)
					registerLiveTestProcess(reg, p2)

					if laterGeneration {
						p1.buffer.Append("stdout", []byte(strings.Repeat("a", 20)))
						testutil.FailErr(t, "first generation", reg.Output.publishLiveOutput(t.Context(), p1, false))
						p1.buffer.Append("stdout", []byte(strings.Repeat("b", 60)))
						netMu.Lock()
						hosts = nil
						netMu.Unlock()
					} else {
						p1.buffer.Append("stdout", []byte(strings.Repeat("a", 80)))
					}

					entered, release := make(chan struct{}), make(chan struct{})
					p1.liveOut.testBeforeWriteHook = func() {
						close(entered)
						<-release
					}
					p1.liveOut.testWriteFileHook = func(leaf string) error {
						if leaf == failLeaf {
							return errors.New("injected leaf failure")
						}
						return nil
					}
					p1Done := make(chan error, 1)
					go func() { p1Done <- reg.Output.publishLiveOutput(t.Context(), p1, false) }()
					<-entered
					p2.buffer.Append("stdout", []byte(strings.Repeat("c", competing)))
					testutil.FailErr(t, "competing publish", reg.Output.publishLiveOutput(t.Context(), p2, false))
					close(release)
					if err := <-p1Done; (err != nil) != (failLeaf != "") {
						t.Fatalf("held publish err = %v, injected failure %q", err, failLeaf)
					}

					var onDisk int64
					for _, h := range []string{p1.Handle, p2.Handle} {
						dir := filepath.Join(outDir, "jobs", h)
						for _, leaf := range []string{"output.txt", "network.jsonl"} {
							onDisk += fileSizeOrZero(t, filepath.Join(dir, leaf))
						}
						entries, err := os.ReadDir(dir)
						if errors.Is(err, os.ErrNotExist) {
							continue
						}
						testutil.FailErr(t, "read live dir", err)
						for _, e := range entries {
							if e.Name() != "output.txt" && e.Name() != "network.jsonl" && e.Name() != "status.json" {
								t.Fatalf("staging file left in %s: %s", h, e.Name())
							}
						}
					}
					if onDisk > sessionCap {
						t.Fatalf("data on disk %d exceeds session cap %d", onDisk, sessionCap)
					}
					if charged := sessionLiveBudgetTotalForTest(reg.Output, "sess"); charged != onDisk {
						t.Fatalf("charged budget %d, want on-disk %d", charged, onDisk)
					}
				})
			}
		}
	}
}

// Over prior and replacement leaf sizes and every allowance, clipping keeps
// the peak mixed-generation footprint within the allowance (or the bytes
// already on disk), only ever keeps the newest suffix of each leaf, keeps
// network records whole, and leaves fitting replacements untouched.
func TestClipDataFilesToPeakBudgetBoundsPeakOverLeafSizes(t *testing.T) {
	const record = `{"h":"a"}` + "\n"
	sizes := []int64{0, 10, 50, 90}
	content := func(leaf string, n int64) []byte {
		if leaf == "network.jsonl" {
			return bytes.Repeat([]byte(record), int(n)/len(record))
		}
		var b strings.Builder
		for i := range n {
			b.WriteByte(byte('a' + i%26))
		}
		return []byte(b.String())
	}
	for _, oldOut := range sizes {
		for _, oldNet := range sizes {
			for _, newOut := range sizes {
				for _, newNet := range sizes {
					for _, avail := range []int64{0, 40, 100, 150} {
						old := map[string]int64{"output.txt": oldOut, "network.jsonl": oldNet}
						orig := []LiveEndedFile{
							{Leaf: "output.txt", Content: content("output.txt", newOut)},
							{Leaf: "network.jsonl", Content: content("network.jsonl", newNet)},
						}
						files := append([]LiveEndedFile(nil), orig...)
						clipDataFilesToPeakBudget(old, files, avail)
						label := fmt.Sprintf("old=%v new=%d/%d avail=%d", old, newOut, newNet, avail)
						if peak := peakBytes(old, files); peak > max(avail, oldOut+oldNet) {
							t.Fatalf("%s: peak %d exceeds allowance", label, peak)
						}
						fits := peakBytes(old, orig) <= avail
						for i, f := range files {
							if !bytes.HasSuffix(orig[i].Content, f.Content) || (fits && !bytes.Equal(f.Content, orig[i].Content)) {
								t.Fatalf("%s: %s clipped to %q from %q", label, f.Leaf, f.Content, orig[i].Content)
							}
						}
						for _, line := range bytes.Split(bytes.TrimSuffix(files[1].Content, []byte("\n")), []byte("\n")) {
							if len(line) > 0 && !json.Valid(line) {
								t.Fatalf("%s: network record cut mid-line: %q", label, files[1].Content)
							}
						}
					}
				}
			}
		}
	}
}
