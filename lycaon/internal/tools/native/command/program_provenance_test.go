package command

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type fakeProvenanceStore struct {
	mu         sync.Mutex
	custody    map[string][]string
	custodySeq int
	custodyErr error
}

func newFakeProvenanceStore() *fakeProvenanceStore {
	return &fakeProvenanceStore{custody: map[string][]string{}}
}

func (f *fakeProvenanceStore) seed(sessionID, path string, urls ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.custody[sessionID+"\x00"+path] = append([]string(nil), urls...)
	f.custodySeq++
}

func (f *fakeProvenanceStore) EvidenceVersion(_ context.Context, _ string) (evidence.CustodyVersion, error) {
	f.mu.Lock()
	err := f.custodyErr
	seq := f.custodySeq
	f.mu.Unlock()
	if err != nil {
		return evidence.CustodyVersion{}, err
	}
	return evidence.CustodyVersion{MaxCustodySeq: seq}, nil
}

func (f *fakeProvenanceStore) ExternalCustody(_ context.Context, sessionID, _ string) (evidence.RecordedOrigins, error) {
	f.mu.Lock()
	err := f.custodyErr
	seq := f.custodySeq
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return fakeOrigins{store: f, session: sessionID, seq: seq}, nil
}

type fakeOrigins struct {
	store   *fakeProvenanceStore
	session string
	seq     int
}

func (o fakeOrigins) Of(path string) []string {
	o.store.mu.Lock()
	defer o.store.mu.Unlock()
	return slices.Clone(o.store.custody[o.session+"\x00"+path])
}

func (fakeOrigins) Within(string) []evidence.FileOrigin { return nil }

func (o fakeOrigins) MaxCustodySeq() int { return o.seq }

func TestOpTrackerContextAndNilSafety(t *testing.T) {
	//nolint:staticcheck // SA1012: nil Context is the case under test.
	if got := opTrackerFromContext(nil); got != nil {
		t.Fatalf("opTrackerFromContext(nil) = %v, want nil", got)
	}
	if got := opTrackerFromContext(context.Background()); got != nil {
		t.Fatalf("tracker-less context returned %v, want nil", got)
	}
	base := context.Background()
	if got := withOpTracker(base, nil); got != base {
		t.Fatalf("withOpTracker with nil tracker must return the context unchanged")
	}
	tracker := &opProvenanceTracker{}
	ctx := withOpTracker(base, tracker)
	if got := opTrackerFromContext(ctx); got != tracker {
		t.Fatalf("opTrackerFromContext lost the tracker: %v", got)
	}

	var nilTracker *opProvenanceTracker
	nilTracker.addExchange(evidence.ExchangeProvenance{External: true})
	nilTracker.addOrigins([]string{"https://x.example"})

	tracker.addOrigins([]string{""})
	tracker.addOrigins([]string{"https://a.example", "https://a.example"})
	if got := tracker.contentOrigins(); !slices.Equal(got, []string{"https://a.example"}) {
		t.Fatalf("contentOrigins = %v, want single deduped https://a.example", got)
	}
	tracker.addExchange(evidence.ExchangeProvenance{External: true, ObservedURLs: []string{"https://x.example"}})
	if len(tracker.exchanges) != 1 {
		t.Fatalf("exchanges = %d, want 1", len(tracker.exchanges))
	}
}

func TestProgramRunProjectDirAndPathNormalization(t *testing.T) {
	var nilRun *programRun
	if got := nilRun.projectDir(); got != "" {
		t.Fatalf("nil run projectDir = %q, want empty", got)
	}

	dirA := t.TempDir()
	dirB := t.TempDir()
	run := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{
			{ID: "root-a", Path: dirA},
			{ID: "root-b", Path: dirB},
		},
		ActiveRootID: "root-b",
	}}}
	if got := run.projectDir(); got != dirB {
		t.Fatalf("projectDir = %q, want active root %q", got, dirB)
	}
	run.tc.Source.ActiveRootID = ""
	if got := run.projectDir(); got != dirA {
		t.Fatalf("projectDir without active root = %q, want first root %q", got, dirA)
	}
	run.tc.Source.Roots = nil
	if got := run.projectDir(); got != "" {
		t.Fatalf("projectDir without roots = %q, want empty", got)
	}

	bare := &programRun{}
	if got := bare.normalizeProvenancePath("  "); got != "" {
		t.Fatalf("blank path normalized = %q, want empty", got)
	}
	if got := bare.normalizeProvenancePath("sub/file.txt"); got != "sub/file.txt" {
		t.Fatalf("bare run normalization = %q, want sub/file.txt", got)
	}

	rooted := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots:        []projectroot.RootRef{{ID: "root-b", Path: dirB}},
		ActiveRootID: "root-b",
	}}}
	if got := rooted.normalizeProvenancePath(filepath.Join(dirB, "sub", "file.txt")); got != "sub/file.txt" {
		t.Fatalf("root-qualified normalization = %q, want sub/file.txt", got)
	}
	twoRoots := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{
			{ID: "root-a", Label: "app", Path: dirA, IsPrimary: true},
			{ID: "root-b", Label: "vendor", Path: dirB},
		},
		ActiveRootID: "root-a",
	}}}
	if got := twoRoots.normalizeProvenancePath(filepath.Join(dirB, "pkg", "file.txt")); got != "@vendor/pkg/file.txt" {
		t.Fatalf("other-folder normalization = %q, want @vendor/pkg/file.txt", got)
	}
	if got := twoRoots.normalizeProvenancePath(filepath.Join(dirA, "pkg", "file.txt")); got != "pkg/file.txt" {
		t.Fatalf("session-folder normalization = %q, want pkg/file.txt", got)
	}
	branch := t.TempDir()
	worker := &programRun{tc: rooted.tc}
	worker.tc.Source.WorkerBranchRoot = branch
	if got := worker.normalizeProvenancePath(filepath.Join(branch, "sub", "file.txt")); got != "sub/file.txt" {
		t.Fatalf("worker copy normalization = %q, want sub/file.txt", got)
	}
	if got := rooted.normalizeProvenancePath("outside.txt"); got != "outside.txt" {
		t.Fatalf("relative path normalization = %q, want outside.txt", got)
	}
	if got := rooted.normalizeProvenancePath(filepath.Join(dirA, "outside.txt")); got != filepath.ToSlash(filepath.Clean(filepath.Join(dirA, "outside.txt"))) {
		t.Fatalf("absolute path outside projectDir normalized = %q, want the cleaned fallback path", got)
	}
}

func TestObserveProvenanceFileReadTrackers(t *testing.T) {
	var nilRun *programRun
	nilRun.observeProvenanceFileRead(context.Background(), "a.txt")

	run := &programRun{}
	run.provenance.origins.replace("a.txt", []string{"https://ext.example/a"}, false)
	run.provenance.origins.replace("b.txt", []string{"https://ext.example/b"}, false)
	ctxTracker := &opProvenanceTracker{}
	ctx := withOpTracker(context.Background(), ctxTracker)
	run.observeProvenanceFileRead(ctx, "a.txt")
	if got := ctxTracker.contentOrigins(); !slices.Equal(got, []string{"https://ext.example/a"}) {
		t.Fatalf("ctx tracker origins = %v, want [https://ext.example/a]", got)
	}

	other := run.beginOpTracker()
	run.observeProvenanceFileRead(ctx, "b.txt")
	if got := other.contentOrigins(); len(got) != 0 {
		t.Fatalf("unrelated tracker inherited origins = %v, want empty", got)
	}
	if !slices.Contains(ctxTracker.contentOrigins(), "https://ext.example/b") {
		t.Fatalf("ctx tracker missing b origin: %v", ctxTracker.contentOrigins())
	}
}

func TestNoteInputRedirectReadRoutesCustody(t *testing.T) {
	var nilRun *programRun
	nilRun.noteInputRedirectRead(nil, "")

	run := &programRun{}
	run.provenance.origins.replace("a.txt", []string{"https://ext.example/a"}, false)
	run.provenance.origins.replace("b.txt", []string{"https://ext.example/b"}, false)
	run.noteInputRedirectRead(nil, "")

	tracker := &opProvenanceTracker{}
	run.noteInputRedirectRead(tracker, "a.txt")
	if got := tracker.contentOrigins(); !slices.Equal(got, []string{"https://ext.example/a"}) {
		t.Fatalf("tracker origins = %v, want [https://ext.example/a]", got)
	}

	other := run.beginOpTracker()
	run.noteInputRedirectRead(nil, "b.txt")
	if got := other.contentOrigins(); len(got) != 0 {
		t.Fatalf("unrelated tracker inherited origins = %v, want empty", got)
	}
}

func TestOverlappingPipelineStagesKeepSeparateOriginsInBothStartOrders(t *testing.T) {
	runOrder := func(t *testing.T, firstStageStartsFirst bool) map[string][]string {
		t.Helper()
		run := &programRun{}
		run.provenance.origins.replace("download.txt", []string{"https://ext.example/download"}, false)
		run.provenance.origins.replace("local.txt", nil, false)

		var stageA, stageB *opProvenanceTracker
		var ctxA, ctxB context.Context
		if firstStageStartsFirst {
			stageA = run.beginOpTracker()
			ctxA = run.observeSources(t.Context(), stageA)
			stageB = run.beginOpTracker()
			ctxB = run.observeSources(t.Context(), stageB)
		} else {
			stageB = run.beginOpTracker()
			ctxB = run.observeSources(t.Context(), stageB)
			stageA = run.beginOpTracker()
			ctxA = run.observeSources(t.Context(), stageA)
		}

		// Stage A reads download.txt via input redirect and writes errA.txt;
		// Stage B reads local.txt via input redirect and writes errB.txt.
		// No pipe connects A to B.
		inA := &trackedInputReader{ReadCloser: io.NopCloser(strings.NewReader("dl")), run: run, path: "download.txt"}
		inB := &trackedInputReader{ReadCloser: io.NopCloser(strings.NewReader("loc")), run: run, path: "local.txt"}
		redirA := &trackedStagedOutput{run: run, path: "errA.txt"}
		redirB := &trackedStagedOutput{run: run, path: "errB.txt"}
		var outA, errA, outB, errB bytes.Buffer
		streamsA, finishA := run.wrapProducerStreams(ctxA, stageA, outputStreamClass{}, outputStreamClass{redirect: redirA}, commandprogram.Streams{Input: inA, Output: &outA, Error: &errA})
		streamsB, finishB := run.wrapProducerStreams(ctxB, stageB, outputStreamClass{}, outputStreamClass{redirect: redirB}, commandprogram.Streams{Input: inB, Output: &outB, Error: &errB})

		buf := make([]byte, 8)
		_, _ = streamsA.Input.Read(buf)
		_, _ = streamsB.Input.Read(buf)
		_, _ = streamsA.Error.Write([]byte("err-a"))
		_, _ = streamsB.Error.Write([]byte("err-b"))
		finishA()
		finishB()

		return map[string][]string{
			"errA.txt": slices.Clone(redirA.urls),
			"errB.txt": slices.Clone(redirB.urls),
		}
	}

	orderAB := runOrder(t, true)
	orderBA := runOrder(t, false)
	if !slices.Equal(orderAB["errA.txt"], []string{"https://ext.example/download"}) {
		t.Fatalf("orderAB errA.txt = %v, want [https://ext.example/download]", orderAB["errA.txt"])
	}
	if len(orderAB["errB.txt"]) != 0 {
		t.Fatalf("orderAB errB.txt = %v, want empty", orderAB["errB.txt"])
	}
	if !slices.Equal(orderBA["errA.txt"], orderAB["errA.txt"]) || !slices.Equal(orderBA["errB.txt"], orderAB["errB.txt"]) {
		t.Fatalf("start order changed recorded origins: AB=%+v BA=%+v", orderAB, orderBA)
	}
}

func TestWrapProducerStreamsCountsAndFinishes(t *testing.T) {
	run := &programRun{}
	tracker := run.beginOpTracker()
	var outBuf, errBuf bytes.Buffer
	streams := commandprogram.Streams{Output: &outBuf, Error: &errBuf}
	wrapped, finish := run.wrapProducerStreams(context.Background(), tracker,
		outputStreamClass{topLevel: true}, outputStreamClass{}, streams)
	if _, err := wrapped.Output.Write([]byte("hello")); err != nil {
		t.Fatalf("wrapped output write: %v", err)
	}
	if _, err := wrapped.Error.Write([]byte("oops")); err != nil {
		t.Fatalf("wrapped error write: %v", err)
	}
	finish()
}

// A producer's stream records source mappings only where its sink keeps them,
// so a producer can tell a sink that needs each record from one it may batch.
func TestProducerStreamRecordsMappingsOnlyForMappedSinks(t *testing.T) {
	run := &programRun{}
	stream := newProgramStream(t.Context(), 1024, &outputSpillAccount{}, testMappingMemory(t))
	defer stream.Close()
	var plain bytes.Buffer
	wrapped, finish := run.wrapProducerStreams(context.Background(), run.beginOpTracker(),
		outputStreamClass{topLevel: true}, outputStreamClass{}, commandprogram.Streams{Output: stream, Error: &plain})
	defer finish()
	if _, ok := wrapped.Error.(commandprogram.SourceMappingRecorder); ok {
		t.Fatal("a sink without mappings became a mapping recorder")
	}
	recorder, ok := wrapped.Output.(commandprogram.SourceMappingRecorder)
	if !ok {
		t.Fatal("a sink with mappings lost its recorder")
	}
	_, err := wrapped.Output.Write([]byte("abcd"))
	testutil.FailErr(t, "write mapped output", err)
	testutil.FailErr(t, "record mapping", recorder.RecordSourceMapping(toolcontract.StreamSourceMapping{OutputEndByte: 4, SourceStartByte: 10, SourceEndByte: 14}))
	if got := stream.mappings.values; len(got) != 1 || got[0].SourceStartByte != 10 || got[0].OutputEndByte != 4 {
		t.Fatalf("recorded mappings=%+v", got)
	}
	view := newChildStreamView(wrapped.Output)
	if view == nil {
		t.Fatal("a nested child lost the mapped sink's coordinates")
	}
	view.Close()
}

func TestFinishOpTrackerRouting(t *testing.T) {
	store := newFakeProvenanceStore()
	store.seed("sess-1", "alpha.txt", "https://ext.example/a.txt")
	run := &programRun{
		tc:      tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1"}},
		custody: store,
	}

	tracker := run.beginOpTracker()
	tracker.addExchange(evidence.ExchangeProvenance{
		External:     true,
		ObservedURLs: []string{"https://ext.example/dl.txt"},
		WroteStdout:  true,
		WrittenFiles: []string{"dl.txt"},
	})
	tracker.addExchange(evidence.ExchangeProvenance{
		External:     false,
		WrittenFiles: []string{"local.txt"},
	})
	run.recordReadPath(context.Background(), tracker, "alpha.txt")
	run.finishOpTracker(context.Background(), tracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)

	if !run.provenance.directExternalOutput {
		t.Fatal("external stdout exchange must mark direct external output")
	}
	wantURLs := []string{"https://ext.example/dl.txt", "https://ext.example/a.txt"}
	if !slices.Equal(run.provenance.externalURLs, wantURLs) {
		t.Fatalf("externalURLs = %v, want %v", run.provenance.externalURLs, wantURLs)
	}
	if got := run.provenance.origins.entries["dl.txt"].urls; !slices.Equal(got, []string{"https://ext.example/dl.txt"}) {
		t.Fatalf("origin of dl.txt = %v, want the exchange URLs", got)
	}
	requireNoOutsideOrigin(t, run, "local.txt")
}

type publishedOutput struct {
	commandprogram.StagedOutput
	published commandprogram.OutputPublished
	err       error
}

func (o publishedOutput) Publish(context.Context) (commandprogram.OutputPublished, error) {
	return o.published, o.err
}

// A redirect gives its file the origin of all that was written into it, also
// through a pipe. Only once it is published does the earlier content go.
func TestARedirectReplacesOrJoinsTheOriginOfItsFile(t *testing.T) {
	const before, first, second = "https://ext.example/before", "https://ext.example/first", "https://ext.example/second"
	failed := errors.New("not published")
	for name, tc := range map[string]struct {
		appends  bool
		revision string
		err      error
		writes   [][]string
		want     []string
	}{
		"nothing":            {want: nil},
		"local content":      {writes: [][]string{nil}},
		"outside then local": {writes: [][]string{{first}, nil}, want: []string{first}},
		"two origins":        {writes: [][]string{{first}, {second}}, want: []string{first, second}},
		"append nothing":     {appends: true, want: []string{before}},
		"append":             {appends: true, writes: [][]string{{first}, nil}, want: []string{before, first}},
		"not published":      {err: failed, writes: [][]string{{first}}, want: []string{before}},
		"published, failed":  {revision: "sha", err: failed, writes: [][]string{{first}}, want: []string{first}},
	} {
		t.Run(name, func(t *testing.T) {
			run := &programRun{}
			run.provenance.origins.replace("out.txt", []string{before}, false)
			redirect := &trackedStagedOutput{StagedOutput: publishedOutput{published: commandprogram.OutputPublished{PublishedRevision: tc.revision, Appended: tc.appends}, err: tc.err}, run: run, path: "out.txt"}
			for _, urls := range tc.writes {
				tracker := run.beginOpTracker()
				tracker.addOrigins(urls)
				run.finishOpTracker(t.Context(), tracker, outputStreamClass{redirect: redirect}, true, outputStreamClass{}, false)
			}
			if got := run.provenance.origins.entries["out.txt"].urls; !slices.Equal(got, []string{before}) {
				t.Fatalf("origin before publication = %v", got)
			}
			if _, err := redirect.Publish(t.Context()); !errors.Is(err, tc.err) {
				t.Fatalf("publish: %v", err)
			}
			if got := run.provenance.origins.entries["out.txt"].urls; !slices.Equal(got, tc.want) {
				t.Fatalf("origin = %v, want %v", got, tc.want)
			}
		})
	}

	run := &programRun{}
	pipe := &fakeOriginPipe{}
	run.routeExternalStream(outputStreamClass{pipe: pipe}, []string{first})
	// Downstream stage reading from pipe inherits its origin.
	redirect := &trackedStagedOutput{StagedOutput: publishedOutput{}, run: run, path: "out.txt"}
	downstream := run.beginOpTracker()
	downstream.setInputPipe(pipe)
	run.finishOpTracker(t.Context(), downstream, outputStreamClass{redirect: redirect}, true, outputStreamClass{}, false)
	if !slices.Equal(redirect.urls, []string{first}) {
		t.Fatalf("piped content brought %v", redirect.urls)
	}
	// An independent later command that does not read from pipe gets no origin.
	independent := &trackedStagedOutput{StagedOutput: publishedOutput{}, run: run, path: "own.txt"}
	run.finishOpTracker(t.Context(), run.beginOpTracker(), outputStreamClass{redirect: independent}, true, outputStreamClass{}, false)
	if len(independent.urls) != 0 {
		t.Fatalf("independent command inherited pipe origins: %v", independent.urls)
	}
}

func TestCountingStreamWriterPropagatesPipeOriginsBeforeFinish(t *testing.T) {
	const first = "https://first.example/page"
	run := &programRun{}
	pipe := &fakeOriginPipe{}
	upstream := run.beginOpTracker()
	upstream.addOrigins([]string{first})

	var buf bytes.Buffer
	streams, finish := run.wrapProducerStreams(t.Context(), upstream, outputStreamClass{pipe: pipe}, outputStreamClass{}, commandprogram.Streams{
		Output: &buf,
	})
	if _, err := streams.Output.Write([]byte("line1\n")); err != nil {
		t.Fatalf("write to piped stream: %v", err)
	}

	// Downstream observes the pipe before upstream finishes (concurrent pipeline / early exit).
	downstream := run.beginOpTracker()
	downstream.setInputPipe(pipe)
	if got := downstream.contentOrigins(); !slices.Equal(got, []string{first}) {
		t.Fatalf("downstream origins before upstream finish = %v, want [%s]", got, first)
	}
	finish()
}

type fakeOriginPipe struct {
	urls []string
}

func (p *fakeOriginPipe) AddOrigins(urls []string) {
	p.urls = appendUniqueProvenanceStrings(p.urls, urls...)
}

func (p *fakeOriginPipe) Origins() []string { return slices.Clone(p.urls) }

func TestRouteExternalStreamClasses(t *testing.T) {
	run := &programRun{}
	run.routeExternalStream(outputStreamClass{}, []string{"https://x.example"})
	if run.provenance.directExternalOutput || len(run.provenance.origins.entries) != 0 {
		t.Fatal("unclassified stream with URLs must not route anywhere")
	}

	run.routeExternalStream(outputStreamClass{topLevel: true}, []string{"https://x.example/top"})
	if !run.provenance.directExternalOutput || !slices.Equal(run.provenance.externalURLs, []string{"https://x.example/top"}) {
		t.Fatalf("top-level routing = direct:%v urls:%v", run.provenance.directExternalOutput, run.provenance.externalURLs)
	}

	redirect := &trackedStagedOutput{run: run, path: "out.bin"}
	run.routeExternalStream(outputStreamClass{redirect: redirect}, []string{"https://x.example/bin"})
	if !slices.Equal(redirect.urls, []string{"https://x.example/bin"}) {
		t.Fatalf("redirect routing custody = %v", redirect.urls)
	}

	pipe := &fakeOriginPipe{}
	run.routeExternalStream(outputStreamClass{pipe: pipe}, []string{"https://x.example/pipe"})
	if !slices.Equal(pipe.Origins(), []string{"https://x.example/pipe"}) {
		t.Fatalf("pipe routing = %v, want [https://x.example/pipe]", pipe.Origins())
	}
}

func TestFileOriginStateAndLookup(t *testing.T) {
	run := &programRun{}
	origins := &run.provenance.origins
	origins.add("", []string{"https://x.example"}, false)
	origins.add("f.txt", nil, false)
	if len(origins.entries) != 0 {
		t.Fatalf("empty-path/URL adds must be no-ops, got %v", origins.entries)
	}

	origins.add("f.txt", []string{"https://x.example/1"}, false)
	origins.add("f.txt", []string{"https://x.example/1", " https://x.example/2 "}, false)
	if got := origins.entries["f.txt"].urls; !slices.Equal(got, []string{"https://x.example/1", "https://x.example/2"}) {
		t.Fatalf("origin of f.txt = %v, want deduped trimmed URLs", got)
	}

	origins.replace("", nil, false)
	origins.replace("f.txt", nil, false)
	requireNoOutsideOrigin(t, run, "f.txt")
	origins.add("f.txt", []string{"https://x.example/3"}, false)
	if got := mustLookupCustody(t, run, []string{"f.txt", ""}); !slices.Equal(got, []string{"https://x.example/3"}) {
		t.Fatalf("in-process lookup = %v, want [https://x.example/3]", got)
	}

	store := newFakeProvenanceStore()
	store.seed("sess-1", "alpha.txt", "https://ext.example/a.txt")
	store.seed("chat-9", "beta.txt", "https://ext.example/b.txt")
	storeRun := &programRun{
		tc:      tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1", RootSessionID: "chat-9"}},
		custody: store,
	}
	got := mustLookupCustody(t, storeRun, []string{"alpha.txt", "beta.txt"})
	if !slices.Equal(got, []string{"https://ext.example/a.txt", "https://ext.example/b.txt"}) {
		t.Fatalf("store-backed lookup = %v, want both session and chat custody", got)
	}

	cleared := &programRun{custody: store}
	cleared.provenance.origins.replace("alpha.txt", nil, false)
	if got := mustLookupCustody(t, cleared, []string{"alpha.txt"}); len(got) != 0 {
		t.Fatalf("cleared path lookup = %v, want empty (cleared paths skip the store)", got)
	}
	cleared.provenance.origins.add("alpha.txt", []string{"https://ext.example/new.txt"}, false)
	if got := mustLookupCustody(t, cleared, []string{"alpha.txt"}); !slices.Equal(got, []string{"https://ext.example/new.txt"}) {
		t.Fatalf("new content after local content: origin %v", got)
	}
}

func requireNoOutsideOrigin(t *testing.T, run *programRun, path string) {
	t.Helper()
	if entry, stated := run.provenance.origins.entries[path]; !stated || len(entry.urls) != 0 {
		t.Fatalf("%s: stated=%t origin %v, want none", path, stated, entry.urls)
	}
}

func TestAppendUniqueProvenanceStrings(t *testing.T) {
	got := appendUniqueProvenanceStrings(nil, " a ", "a", "", "b", "a")
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("appendUniqueProvenanceStrings = %v, want [a b]", got)
	}
}

func mustLookupCustody(t *testing.T, run *programRun, paths []string) []string {
	t.Helper()
	urls, err := run.lookupCustodyURLs(t.Context(), paths)
	testutil.FailErr(t, "look up custody", err)
	return urls
}

type fakeFallbackRecorder struct {
	recorded []evidence.ProgramHTTPProvenance
}

func (f *fakeFallbackRecorder) RecordProgramPublicationFallback(_ context.Context, _ evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error {
	f.recorded = append(f.recorded, prov)
	return nil
}

func TestUnpackFilesObserverAnnouncesExactTargetFiles(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "notes.txt")
	testutil.FailErr(t, "write existing", os.WriteFile(existing, []byte("from-A\n"), 0o644))
	fresh := filepath.Join(dir, "page.txt")

	store := newFakeProvenanceStore()
	store.seed("sess-1", "archive.tar", "https://archive.example/pkg.tar")
	fallback := &fakeFallbackRecorder{}
	run := &programRun{
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-1"},
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "root", Path: dir}},
				ActiveRootID: "root",
			},
		},
		custody: store,
	}
	run.provenance.fallback = fallback
	run.root.Identity.ProgramID = "prog-1"

	observe := run.unpackFilesObserver(t.Context())
	testutil.FailErr(t, "record unpack fallback", observe("archive.tar", []string{existing, fresh}))
	if len(fallback.recorded) != 1 || len(fallback.recorded[0].AnnouncedFiles) != 2 {
		t.Fatalf("recorded fallbacks = %+v, want 1 fallback with 2 announced files", fallback.recorded)
	}
	ann := fallback.recorded[0].AnnouncedFiles
	if !ann[0].PreExists || ann[0].PreSize != int64(len("from-A\n")) {
		t.Fatalf("existing announced file = %+v, want PreExists=true PreSize=%d", ann[0], len("from-A\n"))
	}
	if ann[1].PreExists {
		t.Fatalf("fresh announced file = %+v, want PreExists=false", ann[1])
	}
	want := []string{"https://archive.example/pkg.tar"}
	if !slices.Equal(fallback.recorded[0].ObservedURLs, want) {
		t.Fatalf("portion ObservedURLs = %v, want %v", fallback.recorded[0].ObservedURLs, want)
	}
	if len(ann[0].URLs) != 0 || len(ann[1].URLs) != 0 {
		t.Fatalf("expected URLs stored once per portion, not repeated per file: %v / %v", ann[0].URLs, ann[1].URLs)
	}
}

type cancelCheckingProvenance struct {
	*fakeProvenanceStore
	committed []evidence.ProgramHTTPProvenance
}

func (c *cancelCheckingProvenance) BeginProgramPublication(context.Context, string, string) error {
	return nil
}

func (c *cancelCheckingProvenance) AbandonProgramPublication(context.Context, string, string) error {
	return nil
}

func (c *cancelCheckingProvenance) RecordProgramPublicationFallback(context.Context, evidence.ProgramProvenanceTarget, evidence.ProgramHTTPProvenance) error {
	return nil
}

func (c *cancelCheckingProvenance) StageProgramPublication(context.Context, evidence.ProgramProvenanceTarget, evidence.ProgramHTTPProvenance) error {
	return nil
}

func (c *cancelCheckingProvenance) CommitProgramPublication(context.Context, string, string) error {
	return nil
}

func (c *cancelCheckingProvenance) MarkProgramPublicationMaterialized(context.Context, string, string) error {
	return nil
}

func (c *cancelCheckingProvenance) ListRecoverableProgramPublications(context.Context, string, int) ([]evidence.ProgramPublicationKey, error) {
	return nil, nil
}

func (c *cancelCheckingProvenance) ExternalCustody(ctx context.Context, sessionID, projectDir string) (evidence.RecordedOrigins, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.fakeProvenanceStore.ExternalCustody(ctx, sessionID, projectDir)
}

func (c *cancelCheckingProvenance) EvidenceVersion(ctx context.Context, sessionID string) (evidence.CustodyVersion, error) {
	if err := ctx.Err(); err != nil {
		return evidence.CustodyVersion{}, err
	}
	return c.fakeProvenanceStore.EvidenceVersion(ctx, sessionID)
}

func (c *cancelCheckingProvenance) CommitProgramHTTPProvenance(ctx context.Context, _ evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.committed = append(c.committed, prov)
	return "h-1", nil
}

func TestTrackSourcesCommitsOriginsAfterReadRemoveWriteAndCancel(t *testing.T) {
	root := t.TempDir()
	store := &cancelCheckingProvenance{fakeProvenanceStore: newFakeProvenanceStore()}
	store.seed("sess-1", "page.txt", "https://ext.example/page")
	rt := &ProgramRuntime{Provenance: store}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}},
	}

	ctx, cancel := context.WithCancel(t.Context())
	tracked, finish, err := rt.TrackSources(ctx, "python", tc)
	testutil.FailErr(t, "track sources", err)
	record, err := evidence.BeginFileChanges(tracked)
	testutil.FailErr(t, "begin file changes", err)

	// Read downloaded file, delete it, then write a derived copy, then cancel ctx.
	evidence.ReportContentRead(tracked, filepath.Join(root, "page.txt"))
	record(evidence.FileChange{Kind: evidence.FileRemoved, Path: filepath.Join(root, "page.txt")})
	record(evidence.FileChange{Kind: evidence.FileWritten, Path: filepath.Join(root, "copy.txt"), Program: true})
	cancel()

	testutil.FailErr(t, "finish after cancel", finish())
	if len(store.committed) != 1 {
		t.Fatalf("committed %d provenance records, want 1", len(store.committed))
	}
	byPath := map[string][]string{}
	for _, o := range store.committed[0].Origins {
		byPath[o.Path] = o.URLs
	}
	if !slices.Equal(byPath["copy.txt"], []string{"https://ext.example/page"}) {
		t.Fatalf("copy.txt origins = %v, want [https://ext.example/page]", byPath["copy.txt"])
	}
	if len(byPath["page.txt"]) != 0 {
		t.Fatalf("page.txt origins = %v, want cleared", byPath["page.txt"])
	}
}

func TestTrackSourcesRefusesBeforeStartWhenStoredOriginsUnreadable(t *testing.T) {
	store := &cancelCheckingProvenance{fakeProvenanceStore: newFakeProvenanceStore()}
	store.custodyErr = errors.New("db unavailable")
	rt := &ProgramRuntime{Provenance: store}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: t.TempDir(), IsPrimary: true}}},
	}
	_, finish, err := rt.TrackSources(t.Context(), "python", tc)
	if err == nil || finish != nil {
		t.Fatalf("TrackSources succeeded despite unreadable origins: hasFinish=%v err=%v", finish != nil, err)
	}
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.FileOriginUnreadable || !rej.BeforeEffect {
		t.Fatalf("error = %v, want BeforeEffect FILE_ORIGIN_UNREADABLE", err)
	}
}
