package confine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
)

// fakeRefusalSource echoes host markers unless muted.
type fakeRefusalSource struct {
	mu                sync.Mutex
	writer            *io.PipeWriter
	opened            chan struct{}
	opens             atomic.Int32
	muted             atomic.Bool
	failing           atomic.Bool
	blocked           atomic.Bool
	probing           chan struct{}
	probeCheck        func(context.Context)
	reportBeforeBlock bool
}

func newFakeRefusalSource() *fakeRefusalSource {
	return &fakeRefusalSource{opened: make(chan struct{}, 8)}
}

func (s *fakeRefusalSource) open(ctx context.Context, _ int) (io.ReadCloser, func() error, error) {
	s.opens.Add(1)
	if s.failing.Load() {
		reader, writer := io.Pipe()
		_ = writer.Close()
		return reader, func() error { return errors.New("log: Must be admin to run 'stream' command") }, nil
	}
	reader, writer := io.Pipe()
	s.mu.Lock()
	s.writer = writer
	s.mu.Unlock()
	go func() {
		<-ctx.Done()
		_ = writer.Close()
	}()
	s.opened <- struct{}{}
	return reader, func() error { return nil }, nil
}

func (s *fakeRefusalSource) mark(message string) {
	if s.muted.Load() {
		return
	}
	s.emit(streamEvent{EventType: "logEvent", EventMessage: message, ProcessID: os.Getpid()})
}

// probe appends a refusal after preceding stream events.
func (s *fakeRefusalSource) probe(ctx context.Context, tag string) error {
	if s.probeCheck != nil {
		s.probeCheck(ctx)
	}
	if s.blocked.Load() {
		if s.reportBeforeBlock {
			s.refuse(tag, "Sandbox: lycaon(1) deny(1) file-write-create /tmp/pwc1-settle")
			s.refuse(tag, "Sandbox: lycaon(1) deny(1) file-write-create /tmp/pwc1-settle")
		}
		if s.probing != nil {
			close(s.probing)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if !s.muted.Load() {
		s.refuse(tag, "Sandbox: lycaon(1) deny(1) file-write-create /tmp/pwc1-settle")
	}
	return nil
}

func TestRefusalSettleBoundsTheProbeItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, source := liveWatch(t)
		feed := w.register(testTag, FilesystemRules{})
		source.blocked.Store(true)
		done := make(chan struct{})
		go func() {
			w.settle(t.Context(), feed)
			close(done)
		}()
		select {
		case <-done:
			if feed.snapshot().Witness != WitnessIncomplete {
				t.Fatal("a timed out probe retained a kernel witness")
			}
		case <-t.Context().Done():
			t.Fatal("settle deadline did not bound the probe")
		}
	})
}

func TestRefusalSettlementRetainsCanceledActionContext(t *testing.T) {
	type actionKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), actionKey{}, "action-owner"))
	cancel()
	w, source := liveWatch(t)
	feed := w.register(testTag, FilesystemRules{})
	checked := false
	source.probeCheck = func(probeCtx context.Context) {
		checked = true
		if probeCtx.Value(actionKey{}) != "action-owner" || probeCtx.Err() != nil {
			t.Errorf("settlement lost action values or inherited cancellation: %v", probeCtx)
		}
		if _, ok := probeCtx.Deadline(); !ok {
			t.Error("settlement probe has no deadline")
		}
	}
	w.settle(ctx, feed)
	if !checked || feed.snapshot().Witness != WitnessKernel {
		t.Fatalf("canceled action failed to settle its kernel reports: checked=%v witness=%q", checked, feed.snapshot().Witness)
	}
}

func TestRefusalWatchLossCancelsPendingSettlement(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stop, reported bool
	}{
		{"watch stopped before report", true, false},
		{"watch stopped after report", true, true},
		{"stream ended before report", false, false},
		{"stream ended after report", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, source := liveWatch(t)
			feed := w.register(testTag, FilesystemRules{})
			source.blocked.Store(true)
			source.reportBeforeBlock = tc.reported
			source.probing = make(chan struct{})
			done := make(chan struct{})
			go func() {
				w.settle(t.Context(), feed)
				close(done)
			}()
			select {
			case <-source.probing:
			case <-t.Context().Done():
				t.Fatal("settlement probe did not start")
			}
			if tc.stop {
				w.stop()
			} else {
				source.endStream()
			}
			select {
			case <-done:
			case <-t.Context().Done():
				t.Fatal("stream loss did not cancel its settlement probe")
			}
			if got := feed.snapshot().Witness; got != WitnessIncomplete {
				t.Fatalf("stream-loss witness = %q, want incomplete", got)
			}
			w.mu.Lock()
			pending := len(w.probes)
			w.mu.Unlock()
			if pending != 0 {
				t.Fatalf("stream loss retained %d settlement probes", pending)
			}
		})
	}
}

func (s *fakeRefusalSource) emit(ev streamEvent) {
	s.mu.Lock()
	writer := s.writer
	s.mu.Unlock()
	if writer == nil {
		return
	}
	line, _ := json.Marshal(ev)
	_, _ = writer.Write(append(line, '\n'))
}

func (s *fakeRefusalSource) refuse(tag, report string) {
	s.emit(streamEvent{
		EventType: "logEvent", ProcessImagePath: "/kernel",
		SenderImagePath: "/System/Library/Extensions" + sandboxSenderSuffix,
		EventMessage:    report + "\n" + refusalTagPrefix + tag,
	})
}

// endStream closes the current stream as if the log process exited.
func (s *fakeRefusalSource) endStream() {
	s.mu.Lock()
	writer := s.writer
	s.writer = nil
	s.mu.Unlock()
	if writer != nil {
		_ = writer.Close()
	}
}

func newTestWatch(t *testing.T, source *fakeRefusalSource) *refusalWatchT {
	t.Helper()
	w := &refusalWatchT{feeds: map[string]*refusalFeed{}, probes: map[string]*refusalProbe{}}
	w.start(t.Context(), source)
	t.Cleanup(w.stop)
	return w
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for !cond() {
		if t.Context().Err() != nil {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func liveWatch(t *testing.T) (*refusalWatchT, *fakeRefusalSource) {
	t.Helper()
	source := newFakeRefusalSource()
	w := newTestWatch(t, source)
	waitFor(t, "stream live", func() bool { return w.currentState() == watchLive })
	return w, source
}

func TestRefusalWatchRoutesReportsToTheirAction(t *testing.T) {
	w, source := liveWatch(t)
	rules, _ := projectRules(t)
	feed := w.register(testTag, rules)
	other := w.register("fedcba9876543210fedcba9876543210", rules)
	heard := atomic.Int32{}
	feed.listen(func() { heard.Add(1) })

	source.refuse(testTag, "Sandbox: limactl(9) deny(1) network-bind /tmp/u.sock")
	source.refuse(testTag, "2 duplicate reports for Sandbox: limactl(9) deny(1) network-bind /tmp/u.sock")
	w.settle(t.Context(), feed)

	got := feed.snapshot()
	if got.Witness != WitnessKernel || len(got.Refusals) != 1 {
		t.Fatalf("feed = %+v, want one kernel-witnessed refusal", got)
	}
	if r := got.Refusals[0]; r.Count != 3 || r.Process != "limactl" || r.Recovery != RecoverHostExecution {
		t.Fatalf("refusal = %+v", r)
	}
	if heard.Load() != 1 {
		t.Fatalf("listener heard %d times, want once for one distinct refusal", heard.Load())
	}
	if len(other.snapshot().Refusals) != 0 {
		t.Fatal("another action's feed received the report")
	}
}

func TestRefusalWitnessDegradesWhenReportsMayBeMissing(t *testing.T) {
	source := newFakeRefusalSource()
	source.muted.Store(true)
	w := newTestWatch(t, source)
	<-source.opened
	early := w.register(testTag, FilesystemRules{})
	if got := early.snapshot(); got.Witness != WitnessIncomplete || got.Counted() != nil {
		t.Fatalf("an action bound before the stream was live claimed %+v", got)
	}
	source.muted.Store(false)
	waitFor(t, "stream live", func() bool { return w.currentState() == watchLive })

	late := w.register("fedcba9876543210fedcba9876543210", FilesystemRules{})
	if counted := late.snapshot().Counted(); counted == nil || *counted != 0 {
		t.Fatalf("an action on a live stream counts %v refusals, want none", counted)
	}
	var probeCtx context.Context
	source.probeCheck = func(ctx context.Context) { probeCtx = ctx }
	source.muted.Store(true)
	w.settle(t.Context(), late)
	if late.snapshot().Witness != WitnessIncomplete || late.snapshot().Counted() != nil || probeCtx == nil || !errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("a settle whose probe never streamed left witness %s (probeErr=%v)", late.snapshot().Witness, probeCtx.Err())
	}
}

func TestRefusalWitnessDegradesOnLossAndRestart(t *testing.T) {
	w, source := liveWatch(t)
	lossy := w.register(testTag, FilesystemRules{})
	source.emit(streamEvent{EventType: "lossEvent"})
	waitFor(t, "loss applied", func() bool { return lossy.snapshot().Witness == WitnessIncomplete })

	survivor := w.register("fedcba9876543210fedcba9876543210", FilesystemRules{})
	source.endStream()
	waitFor(t, "restart degrades", func() bool { return survivor.snapshot().Witness == WitnessIncomplete })
	waitFor(t, "stream reopened", func() bool { return source.opens.Load() >= 2 && w.currentState() == watchLive })
}

// Where the platform never reports some refusals, its normal reports still
// count, and a report that breaks off does not.
func TestSupervisedReportsCountUntilOneIsLost(t *testing.T) {
	w := &refusalWatchT{feeds: map[string]*refusalFeed{}, lineages: map[string]*refusalFeed{}, probes: map[string]*refusalProbe{}}
	w.startSupervised()
	feed := w.register(testTag, FilesystemRules{})
	feed.record(kernelRefusal{Operation: "network-outbound", Target: "10.0.0.1:80", Count: 1})
	whole := feed.snapshot()
	if counted := whole.Counted(); whole.Witness != WitnessIncomplete || counted == nil || *counted != 1 {
		t.Fatalf("whole reports = %+v, count = %v, want one", whole, counted)
	}
	feed.degrade(WitnessIncomplete)
	broken := feed.snapshot()
	for name, got := range map[string]SandboxRefusals{
		"broken": broken, "merged before": broken.Merge(whole), "merged after": whole.Merge(broken), "alone": SandboxRefusals{}.Merge(broken),
	} {
		if got.Counted() != nil || len(got.Refusals) != 1 {
			t.Errorf("%s: %+v, want one refusal and no count", name, got)
		}
	}
}

func TestRefusalWatchGivesUpWhenTheStreamNeverGoesLive(t *testing.T) {
	source := newFakeRefusalSource()
	source.failing.Store(true)
	w := newTestWatch(t, source)
	waitFor(t, "unavailable", func() bool { return w.currentState() == watchUnavailable })
	if got := w.register(testTag, FilesystemRules{}).snapshot(); got.Witness != WitnessUnavailable || got.Counted() != nil {
		t.Fatalf("reports = %+v, want unavailable and uncounted", got)
	}
	if source.opens.Load() != refusalStreamFailures {
		t.Fatalf("opened %d streams, want %d", source.opens.Load(), refusalStreamFailures)
	}
}

// However the refusals of an action reach the account, one report each or
// joined from its stages, their number is exact or not known.
func TestDistinctRefusalsAreCountedExactlyOrNotKnown(t *testing.T) {
	refuse := func(from, to int) SandboxRefusals {
		feed := newRefusalFeed(FilesystemRules{})
		for i := from; i < to; i++ {
			for range 2 {
				feed.record(kernelRefusal{Operation: "file-write-create", Target: "/tmp/f" + strconv.Itoa(i), Count: 1})
			}
		}
		return feed.snapshot()
	}
	const most = maxActionRefusals + maxOmittedRefusals
	for _, distinct := range []int{0, 1, maxActionRefusals, maxActionRefusals + 1, most, most + 1, 2 * most} {
		half := distinct / 2
		for name, got := range map[string]SandboxRefusals{
			"one stage":          refuse(0, distinct),
			"two stages":         refuse(0, half).Merge(refuse(half, distinct)),
			"overlapping stages": refuse(0, distinct).Merge(refuse(half, distinct)),
			"again":              refuse(0, half).Merge(refuse(0, distinct)),
		} {
			counted := got.Counted()
			if known := distinct <= most; (counted != nil) != known || known && *counted != distinct || (got.Witness == WitnessKernel) != known {
				t.Errorf("%s: %d refusals counted as %v with witness %s", name, distinct, counted, got.Witness)
			}
			if len(got.Refusals) != min(distinct, maxActionRefusals) {
				t.Errorf("%s: listed %d of %d refusals", name, len(got.Refusals), distinct)
			}
		}
	}
	if got := refuse(0, 1).Merge(refuse(0, 1)).Refusals[0].Count; got != 4 {
		t.Errorf("four reports of one refusal counted as %d", got)
	}
}

// A shortened report names its action only through its process. It is another
// app's when that process is older than the host, and may be any running
// action's when it is younger or gone.
func TestAShortenedReportNobodyCanPlaceIsLost(t *testing.T) {
	gone, young := exec.CommandContext(t.Context(), "true"), exec.CommandContext(t.Context(), "cat")
	testutil.FailErr(t, "run the process that is gone", gone.Run())
	stdin, err := young.StdinPipe()
	testutil.FailErr(t, "open the young process's input", err)
	testutil.FailErr(t, "start the young process", young.Start())
	t.Cleanup(func() { _, _ = stdin.Close(), young.Wait() })
	for _, tt := range []struct {
		name  string
		pid   int
		known bool
	}{{"gone", gone.Process.Pid, false}, {"younger than the host", young.Process.Pid, false}, {"older than the host", 1, true}} {
		t.Run(tt.name, func(t *testing.T) {
			w := &refusalWatchT{feeds: map[string]*refusalFeed{}, lineages: map[string]*refusalFeed{}, probes: map[string]*refusalProbe{}, state: watchLive}
			feed := w.register(testTag, FilesystemRules{})
			w.deliver(streamLine{refusal: kernelRefusal{PID: tt.pid, Operation: "file-write-create", Target: "/a/long", Count: 1, Truncated: true}})
			if got := feed.snapshot(); (got.Counted() != nil) != tt.known {
				t.Fatalf("reports = %+v, want counted %t", got, tt.known)
			}
		})
	}
}

// The kernel can cut two targets to the same text, so a second such report makes
// the number not known, in one action and across a program's stages.
func TestShortenedTargetsAreNotCountedAsOne(t *testing.T) {
	report := kernelRefusal{Operation: "file-write-create", Target: "/a/long", Count: 1}
	for _, truncated := range []bool{false, true} {
		report.Truncated = truncated
		one, two := newRefusalFeed(FilesystemRules{}), newRefusalFeed(FilesystemRules{})
		one.record(report)
		two.record(report)
		if got := one.snapshot().Counted(); got == nil || *got != 1 {
			t.Fatalf("truncated=%t: one report counted as %v", truncated, got)
		}
		stages := one.snapshot().Merge(two.snapshot())
		one.record(report)
		for name, seen := range map[string]SandboxRefusals{"one action": one.snapshot(), "two stages": stages} {
			if (seen.Counted() == nil) != truncated || len(seen.Refusals) != 1 || seen.Refusals[0].Count != 2 {
				t.Fatalf("truncated=%t, %s: %+v", truncated, name, seen)
			}
		}
	}
}

func TestRefusalFeedSuppressesBenignSocketProbes(t *testing.T) {
	feed := newRefusalFeed(FilesystemRules{})
	heard := atomic.Int32{}
	feed.listen(func() { heard.Add(1) })

	for _, target := range []string{
		"/var/run/mDNSResponder",
		"/private/var/run/mDNSResponder",
		"/Users/p/repo/.git/fsmonitor--daemon.ipc",
		"/Users/p/repo/.git/worktrees/w1/fsmonitor--daemon.ipc",
		"fsmonitor--daemon.ipc",
	} {
		feed.record(kernelRefusal{
			Operation: "network-outbound",
			Target:    target,
			Process:   "git",
			Count:     1,
		})
	}
	if got := feed.snapshot(); len(got.Refusals) != 0 || heard.Load() != 0 {
		t.Fatalf("benign socket probes recorded = %+v, heard = %d", got.Refusals, heard.Load())
	}

	feed.record(kernelRefusal{
		Operation: "network-outbound",
		Target:    "/var/run/docker.sock",
		Process:   "docker",
		Count:     1,
	})
	got := feed.snapshot()
	if len(got.Refusals) != 1 || got.Refusals[0].Recovery != RecoverSocketPath || heard.Load() != 1 {
		t.Fatalf("actionable socket refusal = %+v, heard = %d", got.Refusals, heard.Load())
	}
}

func (w *refusalWatchT) currentState() watchState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

func TestParseKernelRefusalAcceptsUntaggedNestedSandboxReinit(t *testing.T) {
	got, ok := parseKernelRefusal("Sandbox: Helper(4242) deny(1) forbidden-sandbox-reinit")
	if !ok {
		t.Fatal("expected untagged forbidden-sandbox-reinit to parse")
	}
	if got.Operation != forbiddenSandboxReinitOp || got.Process != "Helper" || got.PID != 4242 || got.Tag != "" {
		t.Fatalf("parsed = %+v", got)
	}
	if _, ok := parseKernelRefusal("Sandbox: cat(4242) deny(1) file-read-data /etc/passwd"); ok {
		t.Fatal("unexpectedly parsed untagged non-reinit denial")
	}
}

func TestNestedSandboxReinitRoutesByLineageAndDropsUnrelated(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	startChild := func(label string) (*lineage.Lineage, int) {
		line, err := lineage.Open(label, "session-"+label)
		testutil.FailErr(t, "open lineage "+label, err)
		t.Cleanup(func() { line.Close() })
		marker, err := line.SpawnFile()
		testutil.FailErr(t, "spawn file "+label, err)
		t.Cleanup(func() { _ = marker.Close() })
		cmd := exec.CommandContext(t.Context(), "cat")
		cmd.ExtraFiles = []*os.File{marker}
		stdin, err := cmd.StdinPipe()
		testutil.FailErr(t, "stdin pipe "+label, err)
		testutil.FailErr(t, "start child "+label, cmd.Start())
		t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
		return line, cmd.Process.Pid
	}

	lineA, pidA := startChild("action-a")
	lineB, _ := startChild("action-b")

	w := &refusalWatchT{
		feeds:    map[string]*refusalFeed{},
		lineages: map[string]*refusalFeed{},
		probes:   map[string]*refusalProbe{},
		state:    watchLive,
	}
	feedA := w.register("pwc1-a", FilesystemRules{})
	feedB := w.register("pwc1-b", FilesystemRules{})
	w.bindLineage("pwc1-a", string(lineA.ID()))
	w.bindLineage("pwc1-b", string(lineB.ID()))

	// Untagged nested-sandbox refusal from action A reaches only action A.
	w.deliver(streamLine{refusal: kernelRefusal{
		PID:       pidA,
		Process:   "Helper",
		Operation: forbiddenSandboxReinitOp,
		Count:     1,
	}})
	snapA := feedA.snapshot()
	if len(snapA.Refusals) != 1 || snapA.Refusals[0].Recovery != RecoverNestedSandbox || snapA.Refusals[0].Process != "Helper" {
		t.Fatalf("feedA refusals = %+v, want single RecoverNestedSandbox for Helper", snapA.Refusals)
	}
	snapB := feedB.snapshot()
	if len(snapB.Refusals) != 0 || snapB.Witness != WitnessKernel {
		t.Fatalf("feedB = %+v, want empty kernel witness", snapB)
	}

	// Untagged nested-sandbox refusal from an unrelated process is dropped without degrading active feeds.
	unrelated := exec.CommandContext(t.Context(), "cat")
	unrelatedIn, err := unrelated.StdinPipe()
	testutil.FailErr(t, "unrelated stdin", err)
	testutil.FailErr(t, "start unrelated", unrelated.Start())
	t.Cleanup(func() { _ = unrelatedIn.Close(); _ = unrelated.Wait() })

	w.deliver(streamLine{refusal: kernelRefusal{
		PID:       unrelated.Process.Pid,
		Process:   "OtherApp",
		Operation: forbiddenSandboxReinitOp,
		Count:     1,
	}})
	if got := feedA.snapshot(); len(got.Refusals) != 1 || got.Witness != WitnessKernel {
		t.Fatalf("feedA after unrelated reinit = %+v, want unchanged kernel witness", got)
	}
	if got := feedB.snapshot(); len(got.Refusals) != 0 || got.Witness != WitnessKernel {
		t.Fatalf("feedB after unrelated reinit = %+v, want empty kernel witness", got)
	}
}

func TestRefusalFeedKeepsTruncatedPathSeparateFromExactTarget(t *testing.T) {
	feed := newRefusalFeed(FilesystemRules{})
	exact := kernelRefusal{
		Operation: "file-read-data",
		Target:    "/outside/prefix",
		Process:   "cat",
		Count:     1,
	}
	truncated := kernelRefusal{
		Operation: "file-read-data",
		Target:    "/outside/prefix",
		Truncated: true,
		Process:   "cat",
		Count:     1,
	}
	feed.record(exact)
	feed.record(truncated)

	got := feed.snapshot()
	if len(got.Refusals) != 2 {
		t.Fatalf("exact + truncated refusals = %+v, want 2 separate refusals", got.Refusals)
	}
	if got.Refusals[0].Target != "/outside/prefix" || got.Refusals[0].Count != 1 {
		t.Fatalf("first refusal = %+v, want exact /outside/prefix count 1", got.Refusals[0])
	}
	if got.Refusals[1].Target != "/outside/prefix"+truncatedReportSuffix || got.Refusals[1].Count != 1 {
		t.Fatalf("second refusal = %+v, want truncated /outside/prefix count 1", got.Refusals[1])
	}
	if got.Refusals[1].Grant != "" || got.Refusals[1].Recovery != RecoverNone {
		t.Fatalf("truncated refusal retained path grant/recovery: %+v", got.Refusals[1])
	}

	// A second truncated report increments the truncated entry and degrades witness.
	feed.record(truncated)
	after := feed.snapshot()
	if len(after.Refusals) != 2 || after.Refusals[1].Count != 2 || after.Witness != WitnessIncomplete {
		t.Fatalf("repeated truncated refusal = %+v (witness=%q), want count 2 and WitnessIncomplete", after.Refusals, after.Witness)
	}
}
