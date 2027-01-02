package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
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

func (f *fakeProvenanceStore) EvidenceVersion(_ context.Context, _, _ string) (evidence.CustodyVersion, error) {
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

func (o fakeOrigins) Of(file evidence.OriginFile, covered map[string]int) evidence.ExternalContent {
	if seq, ok := covered[o.session]; ok && o.seq <= seq {
		return evidence.ExternalContent{}
	}
	o.store.mu.Lock()
	defer o.store.mu.Unlock()
	return evidence.ExternalContentFrom(slices.Clone(o.store.custody[o.session+"\x00"+file.String()])...)
}

func (fakeOrigins) Within(evidence.OriginFile) []evidence.FileOrigin { return nil }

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
	nilTracker.addOrigins(evidence.ExternalContentFrom("https://x.example"))

	tracker.addOrigins(evidence.ExternalContent{})
	tracker.addOrigins(evidence.ExternalContentFrom("https://a.example", "https://a.example"))
	if got := tracker.contentOrigins(); !got.Held || !slices.Equal(got.URLs, []string{"https://a.example"}) {
		t.Fatalf("contentOrigins = %+v, want held with single deduped https://a.example", got)
	}
	tracker.addExchange(evidence.ExchangeProvenance{External: true, ObservedURLs: []string{"https://x.example"}})
	if len(tracker.exchanges) != 1 {
		t.Fatalf("exchanges = %d, want 1", len(tracker.exchanges))
	}
}

func TestAProgramNamesAFileByItsFolder(t *testing.T) {
	app, vendor, branch, elsewhere, scratch := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	vendorCopy, err := projectroot.BranchDirForID("root-b")
	testutil.FailErr(t, "name the folder in the copy", err)
	run := func(active, branch string) *programRun {
		return &programRun{tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "worker"},
			Host:     tools.InvocationHost{SessionScratchDir: scratch},
			Source: tools.InvocationSource{
				Roots:            []projectroot.RootRef{{ID: "root-a", Label: "app", Path: app, IsPrimary: true}, {ID: "root-b", Label: "vendor", Path: vendor}},
				ActiveRootID:     active,
				WorkerBranchRoot: branch,
			},
		}}
	}
	for name, tc := range map[string]struct {
		run  *programRun
		path string
		want evidence.OriginFile
	}{
		"blank":                   {&programRun{}, "  ", evidence.OriginFile{}},
		"no folders":              {&programRun{}, "sub/file.txt", evidence.FileInRoot("", "sub/file.txt")},
		"own folder":              {run("root-a", ""), filepath.Join(app, "pkg", "file.txt"), evidence.FileInRoot("root-a", "pkg/file.txt")},
		"relative":                {run("root-b", ""), "file.txt", evidence.FileInRoot("root-b", "file.txt")},
		"labeled":                 {run("root-a", ""), "@vendor/file.txt", evidence.FileInRoot("root-b", "file.txt")},
		"other folder":            {run("root-a", ""), filepath.Join(vendor, "file.txt"), evidence.FileInRoot("root-b", "file.txt")},
		"copy of the project":     {run("root-a", branch), filepath.Join(branch, vendorCopy, "sub", "file.txt"), evidence.FileInRoot("root-b", "sub/file.txt")},
		"outside every folder":    {run("root-a", ""), filepath.Join(elsewhere, "file.txt"), evidence.FileOutside(filepath.Join(elsewhere, "file.txt"))},
		"the session's own files": {run("root-a", ""), filepath.Join(scratch, "file.txt"), evidence.FileInSession("worker", "@scratch/file.txt", filepath.Join(scratch, "file.txt"))},
	} {
		if got := tc.run.originFile(tc.path); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestObserveProvenanceFileReadTrackers(t *testing.T) {
	var nilRun *programRun
	nilRun.observeProvenanceFileRead(context.Background(), "a.txt")

	run := &programRun{}
	run.provenance.origins.replaceAt(run.originFile("a.txt"), evidence.ExternalContentFrom("https://ext.example/a"), false, nil)
	run.provenance.origins.replaceAt(run.originFile("b.txt"), evidence.ExternalContentFrom("https://ext.example/b"), false, nil)
	ctxTracker := &opProvenanceTracker{}
	ctx := withOpTracker(context.Background(), ctxTracker)
	run.observeProvenanceFileRead(ctx, "a.txt")
	if got := ctxTracker.contentOrigins(); !got.Held || !slices.Equal(got.URLs, []string{"https://ext.example/a"}) {
		t.Fatalf("ctx tracker origins = %+v, want held [https://ext.example/a]", got)
	}

	other := run.beginOpTracker()
	run.observeProvenanceFileRead(ctx, "b.txt")
	if got := other.contentOrigins(); got.Held {
		t.Fatalf("unrelated tracker inherited origins = %+v, want empty", got)
	}
	if !slices.Contains(ctxTracker.contentOrigins().URLs, "https://ext.example/b") {
		t.Fatalf("ctx tracker missing b origin: %+v", ctxTracker.contentOrigins())
	}
}

func TestNoteInputRedirectReadRoutesCustody(t *testing.T) {
	var nilRun *programRun
	nilRun.recordReadPath(t.Context(), nil, evidence.OriginFile{})

	run := &programRun{}
	run.provenance.origins.replaceAt(run.originFile("a.txt"), evidence.ExternalContentFrom("https://ext.example/a"), false, nil)
	run.provenance.origins.replaceAt(run.originFile("b.txt"), evidence.ExternalContentFrom("https://ext.example/b"), false, nil)
	run.recordReadPath(t.Context(), nil, evidence.OriginFile{})

	tracker := &opProvenanceTracker{}
	run.recordReadPath(t.Context(), tracker, run.originFile("a.txt"))
	if got := tracker.contentOrigins(); !got.Held || !slices.Equal(got.URLs, []string{"https://ext.example/a"}) {
		t.Fatalf("tracker origins = %+v, want held [https://ext.example/a]", got)
	}

	other := run.beginOpTracker()
	run.recordReadPath(t.Context(), nil, run.originFile("b.txt"))
	if got := other.contentOrigins(); got.Held {
		t.Fatalf("unrelated tracker inherited origins = %+v, want empty", got)
	}
}

func TestOverlappingPipelineStagesKeepSeparateOriginsInBothStartOrders(t *testing.T) {
	runOrder := func(t *testing.T, firstStageStartsFirst bool) map[string][]string {
		t.Helper()
		run := &programRun{}
		run.provenance.origins.replaceAt(run.originFile("download.txt"), evidence.ExternalContentFrom("https://ext.example/download"), false, nil)
		run.provenance.origins.replaceAt(run.originFile("local.txt"), evidence.ExternalContent{}, false, nil)

		start := func() (*opProvenanceTracker, context.Context) {
			tracker := run.beginOpTracker()
			ctx := run.observeSources(t.Context(), tracker)
			return tracker, ctx
		}
		var stageA, stageB *opProvenanceTracker
		var ctxA, ctxB context.Context
		if firstStageStartsFirst {
			stageA, ctxA = start()
			stageB, ctxB = start()
		} else {
			stageB, ctxB = start()
			stageA, ctxA = start()
		}

		// Stage A reads download.txt via input redirect and writes errA.txt;
		// Stage B reads local.txt via input redirect and writes errB.txt.
		// No pipe connects A to B.
		inA := &trackedInputReader{ReadCloser: io.NopCloser(strings.NewReader("dl")), run: run, file: run.originFile("download.txt")}
		inB := &trackedInputReader{ReadCloser: io.NopCloser(strings.NewReader("loc")), run: run, file: run.originFile("local.txt")}
		redirA := &trackedStagedOutput{run: run, file: run.originFile("errA.txt")}
		redirB := &trackedStagedOutput{run: run, file: run.originFile("errB.txt")}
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
			"errA.txt": slices.Clone(redirA.content.URLs),
			"errB.txt": slices.Clone(redirB.content.URLs),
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
	if got := stream.mappings.Values(); len(got) != 1 || got[0].SourceStartByte != 10 || got[0].OutputEndByte != 4 {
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
	store.seed("sess-1", "local.txt", "https://ext.example/replaced")
	run := &programRun{
		tc:      tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1"}},
		custody: store,
	}

	tracker := run.beginOpTracker()
	tracker.addExchange(evidence.ExchangeProvenance{
		External:     true,
		ObservedURLs: []string{"https://ext.example/dl.txt"},
		WroteStdout:  true,
	})
	record, err := run.fileChangeObserver(t.Context(), tracker)()
	testutil.FailErr(t, "begin downloads", err)
	record(evidence.FileChange{Path: "dl.txt", External: true, HasURLs: true, URLs: []string{"https://ext.example/dl.txt"}},
		evidence.FileChange{Path: "local.txt", HasURLs: true})
	run.recordReadPath(context.Background(), tracker, run.originFile("alpha.txt"))
	run.finishOpTracker(context.Background(), tracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)

	if !run.provenance.directExternalOutput {
		t.Fatal("external stdout exchange must mark direct external output")
	}
	wantURLs := []string{"https://ext.example/dl.txt", "https://ext.example/a.txt"}
	if !slices.Equal(run.provenance.externalURLs, wantURLs) {
		t.Fatalf("externalURLs = %v, want %v", run.provenance.externalURLs, wantURLs)
	}
	if got := run.provenance.origins.entries[run.originFile("dl.txt")].content.URLs; !slices.Equal(got, []string{"https://ext.example/dl.txt"}) {
		t.Fatalf("origin of dl.txt = %v, want the exchange URLs", got)
	}
	requireNoOutsideOrigin(t, run, "local.txt")
}

type publishedOutput struct {
	commandprogram.StagedOutput
	published    commandprogram.OutputPublished
	err          error
	beforeReturn func()
	onAbandon    func()
}

func (o publishedOutput) Abandon(context.Context) error {
	o.onAbandon()
	return nil
}

func (o publishedOutput) Publish(context.Context) (commandprogram.OutputPublished, error) {
	if o.beforeReturn != nil {
		o.beforeReturn()
	}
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
			run.provenance.origins.replaceAt(run.originFile("out.txt"), evidence.ExternalContentFrom(before), false, nil)
			redirect := &trackedStagedOutput{StagedOutput: publishedOutput{published: commandprogram.OutputPublished{PublishedRevision: tc.revision, Appended: tc.appends}, err: tc.err}, run: run, file: run.originFile("out.txt")}
			for _, urls := range tc.writes {
				tracker := run.beginOpTracker()
				tracker.addOrigins(evidence.ExternalContentFrom(urls...))
				run.finishOpTracker(t.Context(), tracker, outputStreamClass{redirect: redirect}, true, outputStreamClass{}, false)
			}
			if got := run.provenance.origins.entries[run.originFile("out.txt")].content.URLs; !slices.Equal(got, []string{before}) {
				t.Fatalf("origin before publication = %v", got)
			}
			if _, err := redirect.Publish(t.Context()); !errors.Is(err, tc.err) {
				t.Fatalf("publish: %v", err)
			}
			if got := run.provenance.origins.entries[run.originFile("out.txt")].content.URLs; !slices.Equal(got, tc.want) {
				t.Fatalf("origin = %v, want %v", got, tc.want)
			}
		})
	}

	run := &programRun{}
	pipe := &fakeOriginPipe{}
	run.routeExternalStream(outputStreamClass{pipe: pipe}, evidence.ExternalContentFrom(first))
	// Downstream stage reading from pipe inherits its origin.
	redirect := &trackedStagedOutput{StagedOutput: publishedOutput{}, run: run, file: run.originFile("out.txt")}
	downstream := run.beginOpTracker()
	downstream.setInputPipe(pipe)
	run.finishOpTracker(t.Context(), downstream, outputStreamClass{redirect: redirect}, true, outputStreamClass{}, false)
	if !slices.Equal(redirect.content.URLs, []string{first}) {
		t.Fatalf("piped content brought %+v", redirect.content)
	}
	// An independent later command that does not read from pipe gets no origin.
	independent := &trackedStagedOutput{StagedOutput: publishedOutput{}, run: run, file: run.originFile("own.txt")}
	run.finishOpTracker(t.Context(), run.beginOpTracker(), outputStreamClass{redirect: independent}, true, outputStreamClass{}, false)
	if independent.content.Held {
		t.Fatalf("independent command inherited pipe origins: %+v", independent.content)
	}
}

func TestCountingStreamWriterPropagatesPipeOriginsBeforeFinish(t *testing.T) {
	const first = "https://first.example/page"
	run := &programRun{}
	pipe := &fakeOriginPipe{}
	upstream := run.beginOpTracker()
	upstream.addOrigins(evidence.ExternalContentFrom(first))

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
	if got := downstream.contentOrigins(); !got.Held || !slices.Equal(got.URLs, []string{first}) {
		t.Fatalf("downstream origins before upstream finish = %+v, want held [%s]", got, first)
	}
	finish()
}

type fakeOriginPipe struct {
	content evidence.ExternalContent
}

func (p *fakeOriginPipe) AddOrigins(held bool, urls []string) {
	p.content.Add(evidence.ExternalContent{Held: held, URLs: urls})
}

func (p *fakeOriginPipe) Origins() (bool, []string) {
	return p.content.Held, slices.Clone(p.content.URLs)
}

func TestRouteExternalStreamClasses(t *testing.T) {
	run := &programRun{}
	run.routeExternalStream(outputStreamClass{}, evidence.ExternalContentFrom("https://x.example"))
	if run.provenance.directExternalOutput || len(run.provenance.origins.entries) != 0 {
		t.Fatal("unclassified stream with URLs must not route anywhere")
	}

	run.routeExternalStream(outputStreamClass{topLevel: true}, evidence.ExternalContentFrom("https://x.example/top"))
	if !run.provenance.directExternalOutput || !slices.Equal(run.provenance.externalURLs, []string{"https://x.example/top"}) {
		t.Fatalf("top-level routing = direct:%v urls:%v", run.provenance.directExternalOutput, run.provenance.externalURLs)
	}

	redirect := &trackedStagedOutput{run: run, file: run.originFile("out.bin")}
	run.routeExternalStream(outputStreamClass{redirect: redirect}, evidence.ExternalContentFrom("https://x.example/bin"))
	if !slices.Equal(redirect.content.URLs, []string{"https://x.example/bin"}) {
		t.Fatalf("redirect routing custody = %+v", redirect.content)
	}

	pipe := &fakeOriginPipe{}
	run.routeExternalStream(outputStreamClass{pipe: pipe}, evidence.ExternalContentFrom("https://x.example/pipe"))
	if held, got := pipe.Origins(); !held || !slices.Equal(got, []string{"https://x.example/pipe"}) {
		t.Fatalf("pipe routing = (%v, %v), want (true, [https://x.example/pipe])", held, got)
	}
}

func TestMarkUntrustedOutputDirectPipedAndRedirected(t *testing.T) {
	directRun := &programRun{}
	tDirect := directRun.beginOpTracker()
	MarkUntrustedOutput(withOpTracker(t.Context(), tDirect))
	directRun.finishOpTracker(t.Context(), tDirect, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)
	if !directRun.provenance.directExternalOutput || len(directRun.provenance.externalURLs) != 0 {
		t.Fatalf("direct untrusted output = direct:%v urls:%v", directRun.provenance.directExternalOutput, directRun.provenance.externalURLs)
	}

	pipe := &fakeOriginPipe{}
	pipedRun := &programRun{}
	tPiped := pipedRun.beginOpTracker()
	MarkUntrustedOutput(withOpTracker(t.Context(), tPiped))
	pipedRun.finishOpTracker(t.Context(), tPiped, outputStreamClass{pipe: pipe}, true, outputStreamClass{}, false)
	if held, urls := pipe.Origins(); !held || len(urls) != 0 {
		t.Fatalf("piped untrusted output = (%v, %v), want (true, nil)", held, urls)
	}
	downstream := pipedRun.beginOpTracker()
	downstream.setInputPipe(pipe)
	redirect := &trackedStagedOutput{StagedOutput: publishedOutput{}, run: pipedRun, file: pipedRun.originFile("rows.txt")}
	pipedRun.finishOpTracker(t.Context(), downstream, outputStreamClass{redirect: redirect}, true, outputStreamClass{}, false)
	_, err := redirect.Publish(t.Context())
	testutil.FailErr(t, "publish redirect", err)
	changes, err := pipedRun.provenance.origins.changes(func() (evidence.RecordedOrigins, error) { return sessionOrigins{}, nil })
	testutil.FailErr(t, "changes", err)
	if len(changes) != 1 || changes[0].File.String() != "rows.txt" || !changes[0].External || len(changes[0].URLs) != 0 {
		t.Fatalf("addressless redirect changes = %+v, want rows.txt External=true URLs=nil", changes)
	}
}

func TestFileOriginStateAndLookup(t *testing.T) {
	run := &programRun{}
	origins := &run.provenance.origins
	origins.add(run.originFile(""), evidence.ExternalContentFrom("https://x.example"), false)
	origins.add(run.originFile("f.txt"), evidence.ExternalContent{}, false)
	if len(origins.entries) != 0 {
		t.Fatalf("empty-path/unheld adds must be no-ops, got %v", origins.entries)
	}

	origins.add(run.originFile("f.txt"), evidence.ExternalContentFrom("https://x.example/1"), false)
	origins.add(run.originFile("f.txt"), evidence.ExternalContentFrom("https://x.example/1", " https://x.example/2 "), false)
	if got := origins.entries[run.originFile("f.txt")].content.URLs; !slices.Equal(got, []string{"https://x.example/1", "https://x.example/2"}) {
		t.Fatalf("origin of f.txt = %v, want deduped trimmed URLs", got)
	}

	origins.replaceAt(run.originFile(""), evidence.ExternalContent{}, false, nil)
	origins.replaceAt(run.originFile("f.txt"), evidence.ExternalContent{}, false, nil)
	requireNoOutsideOrigin(t, run, "f.txt")
	origins.add(run.originFile("f.txt"), evidence.ExternalContentFrom("https://x.example/3"), false)
	if got := mustLookupCustody(t, run, []string{"f.txt", ""}); !got.Held || !slices.Equal(got.URLs, []string{"https://x.example/3"}) {
		t.Fatalf("in-process lookup = %+v, want held [https://x.example/3]", got)
	}

	store := newFakeProvenanceStore()
	store.seed("sess-1", "alpha.txt", "https://ext.example/a.txt")
	store.seed("chat-9", "beta.txt", "https://ext.example/b.txt")
	storeRun := &programRun{
		tc:      tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1", RootSessionID: "chat-9"}},
		custody: store,
	}
	got := mustLookupCustody(t, storeRun, []string{"alpha.txt", "beta.txt"})
	if !got.Held || !slices.Equal(got.URLs, []string{"https://ext.example/a.txt", "https://ext.example/b.txt"}) {
		t.Fatalf("store-backed lookup = %+v, want both session and chat custody", got)
	}

	cleared := &programRun{custody: store}
	cleared.provenance.origins.replaceAt(cleared.originFile("alpha.txt"), evidence.ExternalContent{}, false, nil)
	if got := mustLookupCustody(t, cleared, []string{"alpha.txt"}); got.Held {
		t.Fatalf("cleared path lookup = %+v, want unheld (cleared paths skip the store)", got)
	}
	cleared.provenance.origins.add(cleared.originFile("alpha.txt"), evidence.ExternalContentFrom("https://ext.example/new.txt"), false)
	if got := mustLookupCustody(t, cleared, []string{"alpha.txt"}); !got.Held || !slices.Equal(got.URLs, []string{"https://ext.example/new.txt"}) {
		t.Fatalf("new content after local content: origin %+v", got)
	}
}

func requireNoOutsideOrigin(t *testing.T, run *programRun, path string) {
	t.Helper()
	if entry, stated := run.provenance.origins.entries[run.originFile(path)]; !stated || entry.content.Held {
		t.Fatalf("%s: stated=%t origin %+v, want none", path, stated, entry.content)
	}
}

func TestAppendUniqueProvenanceStrings(t *testing.T) {
	got := appendUniqueProvenanceStrings(nil, " a ", "a", "", "b", "a")
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("appendUniqueProvenanceStrings = %v, want [a b]", got)
	}
}

func mustLookupCustody(t *testing.T, run *programRun, paths []string) evidence.ExternalContent {
	t.Helper()
	files := make([]evidence.OriginFile, len(paths))
	for i, path := range paths {
		files[i] = run.originFile(path)
	}
	content, err := run.lookupCustody(t.Context(), files)
	testutil.FailErr(t, "look up custody", err)
	return content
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

func (c *cancelCheckingProvenance) MarkProgramPublicationDamaged(context.Context, string, string, string) error {
	return nil
}
func (c *cancelCheckingProvenance) MarkProgramPublicationMaterialized(context.Context, string, string) error {
	return nil
}

func (c *cancelCheckingProvenance) ListRecoverableProgramPublications(context.Context, string, int) ([]evidence.ProgramPublicationKey, error) {
	return nil, nil
}

func (c *cancelCheckingProvenance) ExternalCustody(ctx context.Context, sessionID, excludeWrite string) (evidence.RecordedOrigins, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.fakeProvenanceStore.ExternalCustody(ctx, sessionID, excludeWrite)
}

func (c *cancelCheckingProvenance) EvidenceVersion(ctx context.Context, sessionID, excludeWrite string) (evidence.CustodyVersion, error) {
	if err := ctx.Err(); err != nil {
		return evidence.CustodyVersion{}, err
	}
	return c.fakeProvenanceStore.EvidenceVersion(ctx, sessionID, excludeWrite)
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
		byPath[o.File.String()] = o.URLs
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

type custodyStepOwner int

const (
	stepA custodyStepOwner = iota
	stepB
)

func allInterleavings(nA, nB int) [][]custodyStepOwner {
	var out [][]custodyStepOwner
	cur := make([]custodyStepOwner, 0, nA+nB)
	var dfs func(a, b int)
	dfs = func(a, b int) {
		if a == nA && b == nB {
			out = append(out, slices.Clone(cur))
			return
		}
		if a < nA {
			cur = append(cur, stepA)
			dfs(a+1, b)
			cur = cur[:len(cur)-1]
		}
		if b < nB {
			cur = append(cur, stepB)
			dfs(a, b+1)
			cur = cur[:len(cur)-1]
		}
	}
	dfs(0, 0)
	return out
}

type interleavingScenario struct {
	name            string
	initialF        string // "" if local, URL if outside
	aFetchURL       string // "" if A overwrites F locally, URL if A fetches F from outside
	aDownloadsLocal bool   // true: A downloads from a local address through the publication observer
	bFetchURL       string // "" if B overwrites F locally or copies, URL if B fetches F from outside
	bCopiesToG      bool   // true: B copies F->G; false: B writes F
}

func seedInterleavingProgram(t *testing.T, database *db.Store, st *sessionstore.Repositories, sessionID, receiptID, programID string) {
	t.Helper()
	ctx := t.Context()
	_, err := database.ExecContext(ctx, `INSERT INTO invocation_receipts
		(id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle,
		reversibility, evidence_policy, recovery_policy, status, started_at)
		VALUES (?, ?, ?, ?, 'command', '', '', 'command', 'effect_attempt', 'irreversible', 'result', 'abandon', 'running', '')`,
		receiptID, testdbseed.DefaultProjectID, sessionID, programID,
	)
	testutil.FailErr(t, "seed receipt", err)
	_, err = database.ExecContext(ctx, `INSERT INTO invocation_programs
		(id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest,
		source_ref, source_exact, plan_ref, syntax_validated, state, started_at)
		VALUES (?, ?, ?, 1, '', '', '', '', 0, '', 0, 'running', '')`,
		programID, receiptID, "root-"+programID,
	)
	testutil.FailErr(t, "seed program", err)
	testutil.FailErr(t, "begin pub", st.Evidence.BeginProgramPublication(ctx, sessionID, programID))
}

func newInterleavingRun(st *sessionstore.Repositories, sessionID, dir string) *programRun {
	return &programRun{
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sessionID},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: dir, IsPrimary: true}}},
		},
		custody: st.Evidence,
	}
}

func stageInterleavingRun(ctx context.Context, st *sessionstore.Repositories, run *programRun, sessionID, dir, progID string, obsURLs []string) error {
	origins, err := run.provenance.origins.changes(func() (evidence.RecordedOrigins, error) {
		stored, _, err := run.storedCustody(ctx)
		return stored, err
	})
	if err != nil {
		return err
	}
	return st.Evidence.StageProgramPublication(ctx, evidence.ProgramProvenanceTarget{
		SessionID: sessionID,
	}, evidence.ProgramHTTPProvenance{
		ProgramID:        progID,
		ObservedURLs:     obsURLs,
		UntrustedContent: len(obsURLs) > 0,
		Origins:          origins,
	})
}

// TestOriginInterleavingsPreserveExternalOrigin exhaustively checks all C(10,5)=252
// interleavings of {read, write, record, stage, commit} for two concurrent
// commands across copy and overwrite, with F starting from outside and local.
func TestOriginInterleavingsPreserveExternalOrigin(t *testing.T) {
	const (
		urlInit = "https://init.example/f"
		urlA    = "https://a.example/f"
		urlB    = "https://b.example/f"
	)
	scenarios := []interleavingScenario{
		{name: "outside_F_A_overwrites_B_copies", initialF: urlInit, aFetchURL: "", bCopiesToG: true},
		{name: "outside_F_A_refetches_B_overwrites", initialF: urlInit, aFetchURL: urlInit},
		{name: "outside_F_A_fetches_B_overwrites", initialF: urlInit, aFetchURL: urlA, bCopiesToG: false},
		{name: "local_F_A_fetches_B_overwrites", initialF: "", aFetchURL: urlA, bCopiesToG: false},
		{name: "local_F_A_fetches_B_copies", initialF: "", aFetchURL: urlA, bCopiesToG: true},
		{name: "local_F_A_fetches_B_fetches", initialF: "", aFetchURL: urlA, bFetchURL: urlB, bCopiesToG: false},
		{name: "local_F_A_downloads_local_B_fetches", initialF: "", aDownloadsLocal: true, bFetchURL: urlB, bCopiesToG: false},
	}
	orders := allInterleavings(5, 5)
	if len(orders) != 252 {
		t.Fatalf("expected 252 interleavings, got %d", len(orders))
	}
	ctx := t.Context()

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			database := testdbfixture.Open(t, sc.name+".db")
			st := sessionstore.NewSQL(database)
			dir := t.TempDir()
			fAbs := filepath.Join(dir, "f.txt")
			gAbs := filepath.Join(dir, "g.txt")

			for idx, order := range orders {
				sessID := fmt.Sprintf("sess-%d", idx)
				testdbseed.InsertSession(t, database, sessID, testdbseed.DefaultProjectID)
				if sc.initialF != "" {
					initProg := fmt.Sprintf("init-%d", idx)
					seedInterleavingProgram(t, database, st, sessID, "rcpt-"+initProg, initProg)
					testutil.FailErr(t, "stage init", st.Evidence.StageProgramPublication(ctx, evidence.ProgramProvenanceTarget{
						SessionID: sessID,
					}, evidence.ProgramHTTPProvenance{
						ProgramID: initProg, ObservedURLs: []string{sc.initialF}, UntrustedContent: true,
						Origins: []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "f.txt"), URLs: []string{sc.initialF}}},
					}))
					testutil.FailErr(t, "commit init", st.Evidence.CommitProgramPublication(ctx, sessID, initProg))
				}

				progA := fmt.Sprintf("progA-%d", idx)
				progB := fmt.Sprintf("progB-%d", idx)
				seedInterleavingProgram(t, database, st, sessID, "rcpt-"+progA, progA)
				seedInterleavingProgram(t, database, st, sessID, "rcpt-"+progB, progB)

				runA := newInterleavingRun(st, sessID, dir)
				runB := newInterleavingRun(st, sessID, dir)
				runA.root.Identity.ProgramID, runA.provenance.fallback = progA, st.Evidence
				runB.root.Identity.ProgramID, runB.provenance.fallback = progB, st.Evidence
				writeA := evidence.FileChange{Kind: evidence.FileWritten, Path: fAbs, HasURLs: sc.aDownloadsLocal}
				if sc.aFetchURL != "" {
					writeA.HasURLs, writeA.URLs = true, []string{sc.aFetchURL}
				}
				writeB := evidence.FileChange{Kind: evidence.FileWritten, Path: fAbs}
				if sc.bCopiesToG {
					writeB.Path, writeB.From = gAbs, []string{fAbs}
				} else if sc.bFetchURL != "" {
					writeB.HasURLs, writeB.URLs = true, []string{sc.bFetchURL}
				}
				var obsA, obsB func(...evidence.FileChange)
				var trackerA *opProvenanceTracker

				disk := map[string]string{"f.txt": sc.initialF}
				var bRead string
				aIdx, bIdx := 0, 0

				for _, who := range order {
					if who == stepA {
						switch aIdx {
						case 0: // read/begin
							if sc.aDownloadsLocal {
								trackerA = runA.beginOpTracker()
								observed := runA.observeSources(ctx, trackerA)
								var err error
								obsA, err = evidence.BeginFileChanges(observed, writeA)
								testutil.FailErr(t, "begin local download", err)
							} else {
								var err error
								obsA, err = runA.fileChangeObserver(ctx, nil)(writeA)
								testutil.FailErr(t, "A begin", err)
							}
						case 1: // write
							disk["f.txt"] = sc.aFetchURL
						case 2: // record
							obsA(writeA)
							if sc.aDownloadsLocal {
								runA.finishOpTracker(ctx, trackerA, outputStreamClass{}, false, outputStreamClass{}, false)
							}
						case 3: // stage
							var urls []string
							if sc.aFetchURL != "" {
								urls = []string{sc.aFetchURL}
							}
							testutil.FailErr(t, "A stage", stageInterleavingRun(ctx, st, runA, sessID, dir, progA, urls))
						case 4: // commit
							testutil.FailErr(t, "A commit", st.Evidence.CommitProgramPublication(ctx, sessID, progA))
						}
						aIdx++
					} else {
						switch bIdx {
						case 0: // read/begin
							var err error
							obsB, err = runB.fileChangeObserver(ctx, nil)(writeB)
							testutil.FailErr(t, "B begin", err)
							bRead = disk["f.txt"]
						case 1: // write
							if sc.bCopiesToG {
								disk["g.txt"] = bRead
							} else {
								disk["f.txt"] = sc.bFetchURL
							}
						case 2: // record
							obsB(writeB)
						case 3: // stage
							var urls []string
							if sc.bFetchURL != "" {
								urls = []string{sc.bFetchURL}
							}
							testutil.FailErr(t, "B stage", stageInterleavingRun(ctx, st, runB, sessID, dir, progB, urls))
						case 4: // commit
							testutil.FailErr(t, "B commit", st.Evidence.CommitProgramPublication(ctx, sessID, progB))
						}
						bIdx++
					}
				}

				origins, err := st.Evidence.ExternalCustody(ctx, sessID, "")
				testutil.FailErr(t, "final custody", err)
				for _, file := range []string{"f.txt", "g.txt"} {
					wantURL := disk[file]
					if wantURL == "" {
						continue
					}
					gotURLs := origins.Of(evidence.FileInRoot("r1", file), nil).URLs
					if !slices.Contains(gotURLs, wantURL) {
						t.Fatalf("order #%d (%v): %s holds outside content %q but recorded origins = %v",
							idx, order, file, wantURL, gotURLs)
					}
				}
			}
		})
	}
}

func TestExchangeWithoutAddressKeepsOutsideContent(t *testing.T) {
	run := &programRun{custody: newFakeProvenanceStore()}
	tracker := run.beginOpTracker()
	tracker.addExchange(evidence.ExchangeProvenance{
		External:     true,
		WroteStdout:  true,
		JoinedFiles:  []string{"combined"},
		WrittenTrees: []string{"folder"},
	})
	run.finishOpTracker(t.Context(), tracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)
	got, err := run.programHTTPProvenance(t.Context())
	testutil.FailErr(t, "collect exchange origins", err)
	if !got.UntrustedContent || len(got.ObservedURLs) != 0 || len(got.Origins) != 2 {
		t.Fatalf("exchange without address = %+v", got)
	}
	for _, origin := range got.Origins {
		if !origin.External || len(origin.URLs) != 0 || origin.Folder != (origin.File.String() == "folder") {
			t.Fatalf("file origin = %+v", origin)
		}
	}
}

func (*cancelCheckingProvenance) RecoverDirectWrites(context.Context) error { return nil }

func TestDirectWriteOriginsAcrossInterruption(t *testing.T) {
	for _, outcome := range []string{"interrupted", "published", "refused"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			database := testdbfixture.Open(t, "direct.db")
			for _, id := range []string{"child", "chat", "other"} {
				testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
			}
			st := sessionstore.NewSQL(database)
			rt := &ProgramRuntime{Provenance: st.Evidence}
			tc := newInterleavingRun(st, "child", dir).tc
			tc.Identity.RootSessionID = "chat"
			tracked, finish, err := rt.TrackSources(ctx, "python", tc)
			testutil.FailErr(t, "start direct call", err)
			change := evidence.FileChange{Path: filepath.Join(dir, "derived"), Kind: evidence.FileWritten, Program: true}
			MarkUntrustedOutput(tracked)
			published, err := evidence.BeginFileChanges(tracked, change)
			testutil.FailErr(t, "announce write", err)
			check := func(want bool) {
				t.Helper()
				for _, id := range []string{"child", "chat", "other"} {
					got, err := rt.Provenance.ExternalCustody(ctx, id, "")
					testutil.FailErr(t, "read custody", err)
					content := got.Of(evidence.FileInRoot("r1", "derived"), nil)
					if content.Held != (want && id != "other") || len(content.URLs) != 0 || got.Of(evidence.FileInRoot("r1", "sibling"), nil).Held {
						t.Fatalf("%s origin = %+v, want held=%v for the writing sessions", id, content, want)
					}
				}
			}
			check(true)
			if outcome != "refused" {
				testutil.FailErr(t, "write derived file", os.WriteFile(change.Path, []byte("outside"), 0o600))
			}
			if outcome == "published" {
				published(change)
			}
			if outcome != "interrupted" {
				testutil.FailErr(t, "finish direct call", finish())
			}
			rt = &ProgramRuntime{Provenance: sessionstore.NewSQL(database).Evidence}
			for range 2 {
				testutil.FailErr(t, "recover direct writes", rt.RecoverProgramPublications(ctx, nil))
				check(outcome != "refused")
				version, err := rt.Provenance.EvidenceVersion(ctx, "chat", "")
				testutil.FailErr(t, "read settled version", err)
				if version.HasStaged {
					t.Fatal("write intent survived settlement")
				}
			}
		})
	}
}

func TestARedirectReleasesItsStageWhenOriginReadsFail(t *testing.T) {
	store := newFakeProvenanceStore()
	run := &programRun{custody: store, tc: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s"}}}
	_, _, err := run.storedCustody(t.Context())
	testutil.FailErr(t, "read previous origins", err)
	store.custodyErr = errors.New("store unavailable")
	abandoned := 0
	redirect := trackedStagedOutput{run: run, file: run.originFile("out"), StagedOutput: publishedOutput{
		beforeReturn: func() { t.Fatal("published despite unreadable origins") },
		onAbandon:    func() { abandoned++ },
	}}
	_, err = redirect.Publish(t.Context())
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.FileOriginUnreadable || !rej.BeforeEffect || abandoned != 1 {
		t.Fatalf("publish returned %v and abandoned %d times", err, abandoned)
	}
}

func TestARedirectCannotClearAnotherWritersLaterContent(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct{ folder, committed bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		t.Run(fmt.Sprintf("folder=%t/committed=%t", tc.folder, tc.committed), func(t *testing.T) {
			database := testdbfixture.Open(t, "writes.db")
			testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
			st := sessionstore.NewSQL(database)
			dir := t.TempDir()
			target := evidence.ProgramProvenanceTarget{SessionID: "session"}
			run := newInterleavingRun(st, "session", dir)
			const name = "dir/out"
			old := evidence.FileOrigin{File: run.originFile(name), URLs: []string{"https://old.example/page"}}
			_, err := st.Evidence.CommitProgramHTTPProvenance(ctx, target, evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{old}})
			testutil.FailErr(t, "seed old content", err)
			current := evidence.FileOrigin{File: run.originFile(name), External: true, URLs: []string{}, Folder: tc.folder}
			if tc.folder {
				current.File = run.originFile("dir")
			}
			change := evidence.ProgramHTTPProvenance{DirectWriteID: "other", Tool: "python", Origins: []evidence.FileOrigin{current}}
			output := publishedOutput{beforeReturn: func() {
				testutil.FailErr(t, "announce concurrent content", st.Evidence.RecordProgramPublicationFallback(ctx, target, change))
			}}
			redirect := trackedStagedOutput{StagedOutput: output, run: run, file: run.originFile(name)}
			_, err = redirect.Publish(ctx)
			testutil.FailErr(t, "publish local redirect", err)
			check := func(phase string) {
				t.Helper()
				content := mustLookupCustody(t, run, []string{name})
				if !content.Held || len(content.URLs) != 0 {
					t.Fatalf("%s returned %+v, want only the newer outside content", phase, content)
				}
			}
			check("pending")
			local, err := run.programHTTPProvenance(ctx)
			testutil.FailErr(t, "collect local origins", err)
			_, err = st.Evidence.CommitProgramHTTPProvenance(ctx, target, local)
			testutil.FailErr(t, "commit local content", err)
			check("still pending")
			if !tc.committed {
				change.Origins = []evidence.FileOrigin{}
			}
			_, err = st.Evidence.CommitProgramHTTPProvenance(ctx, target, change)
			testutil.FailErr(t, "settle concurrent content", err)
			fresh := newInterleavingRun(st, "session", dir)
			if got := mustLookupCustody(t, fresh, []string{name}); got.Held != tc.committed || len(got.URLs) != 0 {
				t.Fatalf("after settlement got %+v, want outside=%t without an address", got, tc.committed)
			}
			if !tc.committed {
				return
			}
			check("committed")
			// A later local write covers both committed records.
			redirect.StagedOutput = publishedOutput{}
			_, err = redirect.Publish(ctx)
			testutil.FailErr(t, "publish a later local redirect", err)
			if content := mustLookupCustody(t, run, []string{name}); content.Held {
				t.Fatalf("later local redirect still has outside content: %+v", content)
			}
		})
	}
}

type countingCustodyStore struct {
	loads    int
	versions int
	records  int
	pending  map[string]int
}

func (c *countingCustodyStore) ExternalCustody(_ context.Context, _, _ string) (evidence.RecordedOrigins, error) {
	c.loads++
	return fakeOrigins{store: &fakeProvenanceStore{}, session: "sess-1", seq: 1}, nil
}

func (c *countingCustodyStore) EvidenceVersion(_ context.Context, _, excludeWrite string) (evidence.CustodyVersion, error) {
	c.versions++
	hasOther := false
	for w, n := range c.pending {
		if w != excludeWrite && n > 0 {
			hasOther = true
			break
		}
	}
	return evidence.CustodyVersion{MaxCustodySeq: 1, HasStaged: hasOther}, nil
}

func (c *countingCustodyStore) RecordProgramPublicationFallback(_ context.Context, _ evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error {
	c.records++
	if c.pending == nil {
		c.pending = map[string]int{}
	}
	id := prov.DirectWriteID
	if id == "" {
		id = prov.ProgramID
	}
	c.pending[id]++
	return nil
}

func TestRepeatedWritesToOneFileMakeOneRecordAndOneLoad(t *testing.T) {
	store := &countingCustodyStore{}
	dir := t.TempDir()
	run := &programRun{
		tc:      tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1", RootSessionID: "sess-1"}, Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"}},
		custody: store,
		provenance: programProvenanceState{
			fallback:      store,
			directWriteID: "write-1",
		},
	}
	tracker := &opProvenanceTracker{}
	tracker.origins.Add(evidence.ExternalContent{Held: true, URLs: []string{"https://example.test/feed"}})
	observe := run.fileChangeObserver(t.Context(), tracker)
	target := filepath.Join(dir, "out.txt")
	for range 10 {
		finish, err := observe(evidence.FileChange{Kind: evidence.FileJoined, Path: target, Program: true})
		if err != nil {
			t.Fatalf("observe write: %v", err)
		}
		finish(evidence.FileChange{Kind: evidence.FileJoined, Path: target, Program: true})
	}
	if store.loads != 1 {
		t.Fatalf("ExternalCustody loads = %d, want 1", store.loads)
	}
	if store.records != 1 {
		t.Fatalf("fallback records = %d, want 1", store.records)
	}
}

// Other writes may be pending the whole time, and a worker has two records to ask.
func TestTheStoreIsAskedOnceForAllTheFilesThatAWalkReads(t *testing.T) {
	asked := func(files int) [2]int {
		store := &countingCustodyStore{pending: map[string]int{"another write": 1}}
		run := &programRun{custody: store, tc: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "worker", RootSessionID: "chat"}}}
		tracker := run.beginOpTracker()
		ctx := run.observeSources(t.Context(), tracker)
		for i := range files {
			run.observeProvenanceFileRead(ctx, fmt.Sprintf("dir/%d.txt", i))
		}
		tracker.contentOrigins()
		return [2]int{store.versions, store.loads}
	}
	if one, many := asked(1), asked(200); one != many {
		t.Fatalf("versions and records asked for 200 files = %v, want %v as for one", many, one)
	}
}

func TestAnOriginRecordedAfterTheReadStillMarksTheOutput(t *testing.T) {
	store := newFakeProvenanceStore()
	run := &programRun{custody: store, tc: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}}}
	tracker := run.beginOpTracker()
	ctx := run.observeSources(t.Context(), tracker)
	budget, err := commandprogram.NewByteBudget("stream_throughput_bytes", 64)
	testutil.FailErr(t, "create budget", err)
	pipe, err := commandprogram.NewBytePipe(t.Context(), budget, nil)
	testutil.FailErr(t, "create pipe", err)
	out, _ := countProducerStream(pipe, pipe, tracker)
	want := []string{}
	for _, name := range []string{"first.txt", "second.txt"} {
		run.observeProvenanceFileRead(ctx, name)
		store.seed("session", name, "https://ext.example/"+name)
		want = append(want, "https://ext.example/"+name)
		written := make(chan error, 1)
		go func() {
			_, err := out.Write([]byte("line"))
			written <- err
		}()
		_, err = io.ReadFull(pipe, make([]byte, 4))
		testutil.FailErr(t, "read output", err)
		testutil.FailErr(t, "write output", <-written)
		if held, urls := pipe.Origins(); !held || !slices.Equal(urls, want) {
			t.Fatalf("after %s the output carries held=%t %v, want %v", name, held, urls, want)
		}
	}
}

func TestAReadWithoutAReadableRecordCountsAsOutsideContent(t *testing.T) {
	store := newFakeProvenanceStore()
	run := &programRun{custody: store, tc: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}}}
	tracker := run.beginOpTracker()
	ctx := run.observeSources(t.Context(), tracker)
	run.observeProvenanceFileRead(ctx, "a.txt")
	store.custodyErr = errors.New("store unavailable")
	if got := tracker.contentOrigins(); !got.Held {
		t.Fatalf("origin = %+v, want outside content", got)
	}
}

func TestRouteReadableStreamMarksOutputPipesAndSessionFoldersOnly(t *testing.T) {
	readable := evidence.ExternalContentFrom("https://pages.example/one")

	t.Run("topLevel", func(t *testing.T) {
		run := &programRun{}
		run.routeReadableStream(outputStreamClass{topLevel: true}, readable)
		if !run.provenance.directExternalOutput || !slices.Equal(run.provenance.externalURLs, readable.URLs) {
			t.Fatalf("topLevel direct=%v urls=%v", run.provenance.directExternalOutput, run.provenance.externalURLs)
		}
	})

	t.Run("pipe", func(t *testing.T) {
		run := &programRun{}
		pipe := &opProvenanceTracker{}
		run.routeReadableStream(outputStreamClass{pipe: pipe}, readable)
		if got := pipe.contentOrigins(); !got.Held || !slices.Equal(got.URLs, readable.URLs) {
			t.Fatalf("pipe origins = %+v, want %+v", got, readable)
		}
	})

	for _, tc := range []struct {
		name     string
		file     evidence.OriginFile
		wantHeld bool
	}{
		{"scratch redirect", evidence.FileInSession("sess-1", "@scratch/out.txt", "/tmp/scratch/out.txt"), true},
		{"output redirect", evidence.FileInSession("sess-1", "@output/out.txt", "/tmp/output/out.txt"), true},
		{"project redirect", evidence.FileInRoot("root-1", "dist/product.txt"), false},
		{"outside redirect", evidence.FileOutside("/tmp/other/product.txt"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &programRun{}
			staged := &trackedStagedOutput{run: run, file: tc.file}
			run.routeReadableStream(outputStreamClass{redirect: staged}, readable)
			if staged.content.Held != tc.wantHeld {
				t.Fatalf("redirect %s held=%v, want %v (urls=%v)", tc.file, staged.content.Held, tc.wantHeld, staged.content.URLs)
			}
		})
	}
}

type countingWithinOrigins struct {
	inner       evidence.RecordedOrigins
	withinCalls int
}

func (c *countingWithinOrigins) Of(file evidence.OriginFile, covered map[string]int) evidence.ExternalContent {
	return c.inner.Of(file, covered)
}

func (c *countingWithinOrigins) Within(folder evidence.OriginFile) []evidence.FileOrigin {
	c.withinCalls++
	return c.inner.Within(folder)
}

func (c *countingWithinOrigins) MaxCustodySeq() int {
	return c.inner.MaxCustodySeq()
}

type countingLedgerCustodyStore struct {
	origins  *countingWithinOrigins
	seq      int
	loads    int
	versions int
}

func (s *countingLedgerCustodyStore) ExternalCustody(_ context.Context, _, _ string) (evidence.RecordedOrigins, error) {
	s.loads++
	return s.origins, nil
}

func (s *countingLedgerCustodyStore) EvidenceVersion(_ context.Context, _, _ string) (evidence.CustodyVersion, error) {
	s.versions++
	return evidence.CustodyVersion{MaxCustodySeq: s.seq}, nil
}

func TestExternalReadableOriginsCostWithManyRecordedFiles(t *testing.T) {
	dir := t.TempDir()
	const totalFiles = 2000
	records := make([]evidence.Record, 0, totalFiles)
	for i := range totalFiles {
		rec := evidence.Record{
			Handle:     fmt.Sprintf("write#%d", i+1),
			Kind:       "write",
			SourceTool: "command",
			Path:       fmt.Sprintf("pkg/file_%04d.go", i),
			RootID:     "r1",
		}
		rec.SetCustodySeq(i + 1)
		if i == totalFiles-1 {
			rec.Custody.External = true
			rec.URL = "https://pages.example/downloaded"
		}
		records = append(records, rec)
	}
	roots := evidence.CitationRoots{
		Roots:        []projectroot.RootRef{{ID: "r1", Path: dir, IsPrimary: true}},
		ActiveRootID: "r1",
	}
	counted := &countingWithinOrigins{
		inner: evidence.LedgerOrigins{
			SessionID: "sess-1",
			Ledger:    evidence.AssembleLedger(records),
			Roots:     roots,
		},
	}
	store := &countingLedgerCustodyStore{origins: counted, seq: totalFiles}
	run := &programRun{
		custody: store,
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-1", RootSessionID: "sess-1"},
			Source:   tools.InvocationSource{Roots: roots.Roots, ActiveRootID: "r1"},
		},
	}
	cwd := filepath.Join(dir, "pkg")

	start := time.Now()
	const launches = 100
	for range launches {
		got := run.externalReadableOrigins(t.Context(), cwd)
		if !got.Held || !slices.Equal(got.URLs, []string{"https://pages.example/downloaded"}) {
			t.Fatalf("externalReadableOrigins = %+v", got)
		}
	}
	elapsed := time.Since(start)
	t.Logf("100 externalReadableOrigins lookups over %d recorded files: %v (loads=%d, withinCalls=%d, versions=%d)",
		totalFiles, elapsed, store.loads, counted.withinCalls, store.versions)

	if store.loads != 1 {
		t.Fatalf("ExternalCustody loads = %d, want 1", store.loads)
	}
	// First launch scans the single attached root once (cwd is inside r1 so not
	// scanned twice); the other 99 launches hit the in-memory cache.
	if counted.withinCalls != 1 {
		t.Fatalf("Within scans = %d, want 1", counted.withinCalls)
	}

	// Recording a new external file inside the program invalidates the cache.
	run.provenance.origins.add(evidence.FileInRoot("r1", "extra.txt"), evidence.ExternalContentFrom("https://pages.example/extra"), false)
	updated := run.externalReadableOrigins(t.Context(), cwd)
	if !updated.Held || !slices.Contains(updated.URLs, "https://pages.example/downloaded") || !slices.Contains(updated.URLs, "https://pages.example/extra") {
		t.Fatalf("updated externalReadableOrigins = %+v, want both URLs", updated)
	}
}

func TestLateReadableOriginsPropagateThroughExitedPipelineStages(t *testing.T) {
	dir := t.TempDir()
	scratchDir := t.TempDir()
	roots := []projectroot.RootRef{{ID: "r1", Path: dir, IsPrimary: true}}
	store := &countingLedgerCustodyStore{
		origins: &countingWithinOrigins{
			inner: evidence.LedgerOrigins{
				SessionID: "sess-1",
				Ledger:    evidence.AssembleLedger(nil),
				Roots:     evidence.CitationRoots{Roots: roots, ActiveRootID: "r1"},
			},
		},
	}
	run := &programRun{
		custody: store,
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-1", RootSessionID: "sess-1"},
			Source:   tools.InvocationSource{Roots: roots, ActiveRootID: "r1"},
			Host:     tools.InvocationHost{SessionScratchDir: scratchDir},
		},
	}

	budget, err := commandprogram.NewByteBudget("test", 1<<20)
	testutil.FailErr(t, "budget", err)
	pipe1, err := commandprogram.NewBytePipe(t.Context(), budget, nil)
	testutil.FailErr(t, "pipe1", err)
	pipe2, err := commandprogram.NewBytePipe(t.Context(), budget, nil)
	testutil.FailErr(t, "pipe2", err)

	// Stage 1 (external program) starts when no external content exists yet.
	stage1 := run.beginOpTracker()
	stage1.addReadableOrigins(run.externalReadableOrigins(t.Context(), dir))
	if stage1.readableOrigins().Held {
		t.Fatal("stage1 unexpectedly had readable origins before download")
	}

	// Stage 2 (downstream pipe stage) reads from pipe1, writes to pipe2, and exits BEFORE stage 1 finishes.
	stage2 := run.beginOpTracker()
	stage2.setInputPipe(pipe1.ConsumerEnd().(originPipeReader))
	run.finishOpTracker(t.Context(), stage2, outputStreamClass{pipe: pipe2}, true, outputStreamClass{}, false)

	// Stage 3a (top-level stdout) reads from pipe2 and exits BEFORE stage 1 finishes.
	stage3a := run.beginOpTracker()
	stage3a.setInputPipe(pipe2.ConsumerEnd().(originPipeReader))
	run.finishOpTracker(t.Context(), stage3a, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)

	// Stage 3b (already-published redirect into $scratch) also reads from pipe2 and finishes BEFORE stage 1.
	redirFile := run.sessionFile("@scratch/out.txt")
	redir := &trackedStagedOutput{run: run, file: redirFile, published: true}
	stage3b := run.beginOpTracker()
	stage3b.setInputPipe(pipe2.ConsumerEnd().(originPipeReader))
	run.finishOpTracker(t.Context(), stage3b, outputStreamClass{redirect: redir}, true, outputStreamClass{}, false)

	// While stage 1 is still running, a parallel stage downloads a file into a readable folder.
	const lateURL = "https://parallel.example/fetched.txt"
	run.provenance.origins.add(evidence.FileInRoot("r1", "fetched.txt"), evidence.ExternalContentFrom(lateURL), false)

	// Stage 1 ends: re-checking externalReadableOrigins marks pipe1, which propagates through
	// the already-exited stage2 -> pipe2 -> stage3a (top-level stdout) and stage3b ($scratch/out.txt).
	stage1.addReadableOrigins(run.externalReadableOrigins(t.Context(), dir))
	run.finishOpTracker(t.Context(), stage1, outputStreamClass{pipe: pipe1}, true, outputStreamClass{}, false)

	if !run.provenance.directExternalOutput || !slices.Contains(run.provenance.externalURLs, lateURL) {
		t.Fatalf("top-level external output = (%v, %v), want late URL %q", run.provenance.directExternalOutput, run.provenance.externalURLs, lateURL)
	}
	redirOrigin := run.provenance.origins.of(redirFile, store.origins)
	if !redirOrigin.Held || !slices.Contains(redirOrigin.URLs, lateURL) {
		t.Fatalf("published redirect origin = %+v, want late URL %q", redirOrigin, lateURL)
	}
}
