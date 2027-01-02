package command

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

type fakeProvenanceStore struct {
	mu        sync.Mutex
	custody   map[string][]string
	lookupErr error
}

func newFakeProvenanceStore() *fakeProvenanceStore {
	return &fakeProvenanceStore{custody: map[string][]string{}}
}

func (f *fakeProvenanceStore) seed(sessionID, path string, urls ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.custody[sessionID+"\x00"+path] = append([]string(nil), urls...)
}

func (f *fakeProvenanceStore) ExternalCustodyForPaths(_ context.Context, target evidence.ProgramProvenanceTarget, paths []string) (evidence.ExternalContent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupErr != nil {
		return evidence.ExternalContent{}, f.lookupErr
	}
	var urls []string
	for _, p := range paths {
		for _, u := range append(slices.Clone(f.custody[target.SessionID+"\x00"+p]), f.custody[target.ChatSessionID+"\x00"+p]...) {
			if !slices.Contains(urls, u) {
				urls = append(urls, u)
			}
		}
	}
	return evidence.ExternalContentFrom(urls...), nil
}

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
	nilTracker.addReadPath("a.txt")

	tracker.addReadPath("")
	tracker.addReadPath("a.txt")
	tracker.addReadPath("a.txt")
	if len(tracker.readPaths) != 1 || tracker.readPaths[0] != "a.txt" {
		t.Fatalf("readPaths = %v, want single deduped a.txt", tracker.readPaths)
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
	if got := bare.normalizeProvenancePath("", "  "); got != "" {
		t.Fatalf("blank path normalized = %q, want empty", got)
	}
	if got := bare.normalizeProvenancePath("", "sub/file.txt"); got != "sub/file.txt" {
		t.Fatalf("bare run normalization = %q, want sub/file.txt", got)
	}

	rooted := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots:        []projectroot.RootRef{{ID: "root-b", Path: dirB}},
		ActiveRootID: "root-b",
	}}}
	if got := rooted.normalizeProvenancePath("root-b", "sub/file.txt"); got != "sub/file.txt" {
		t.Fatalf("root-qualified normalization = %q, want sub/file.txt", got)
	}
	if got := rooted.normalizeProvenancePath("root-unknown", filepath.Join(dirB, "sub", "file.txt")); got != "sub/file.txt" {
		t.Fatalf("unknown-root normalization = %q, want sub/file.txt", got)
	}
	twoRoots := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{
			{ID: "root-a", Label: "app", Path: dirA, IsPrimary: true},
			{ID: "root-b", Label: "vendor", Path: dirB},
		},
		ActiveRootID: "root-a",
	}}}
	if got := twoRoots.normalizeProvenancePath("root-b", "pkg/file.txt"); got != "@vendor/pkg/file.txt" {
		t.Fatalf("other-folder normalization = %q, want @vendor/pkg/file.txt", got)
	}
	if got := twoRoots.normalizeProvenancePath("root-a", "pkg/file.txt"); got != "pkg/file.txt" {
		t.Fatalf("session-folder normalization = %q, want pkg/file.txt", got)
	}
	if got := rooted.normalizeProvenancePath("", "outside.txt"); got != "outside.txt" {
		t.Fatalf("relative path normalization = %q, want outside.txt", got)
	}
	if got := rooted.normalizeProvenancePath("", filepath.Join(dirA, "outside.txt")); got != filepath.ToSlash(filepath.Clean(filepath.Join(dirA, "outside.txt"))) {
		t.Fatalf("absolute path outside projectDir normalized = %q, want the cleaned fallback path", got)
	}
}

func TestObserveProvenanceFileReadTrackers(t *testing.T) {
	var nilRun *programRun
	nilRun.observeProvenanceFileRead(context.Background(), "", "a.txt")

	run := &programRun{}
	ctxTracker := &opProvenanceTracker{}
	ctx := withOpTracker(context.Background(), ctxTracker)
	run.observeProvenanceFileRead(ctx, "", "a.txt")
	if !slices.Equal(ctxTracker.readPaths, []string{"a.txt"}) {
		t.Fatalf("ctx tracker readPaths = %v, want [a.txt]", ctxTracker.readPaths)
	}

	active := run.beginOpTracker()
	run.observeProvenanceFileRead(ctx, "", "b.txt")
	if !slices.Equal(active.readPaths, []string{"b.txt"}) {
		t.Fatalf("active tracker readPaths = %v, want [b.txt]", active.readPaths)
	}
	if !slices.Contains(ctxTracker.readPaths, "b.txt") {
		t.Fatalf("ctx tracker missing b.txt: %v", ctxTracker.readPaths)
	}
	if len(run.provenance.activeTrackers) != 1 {
		t.Fatalf("activeTrackers = %d, want 1", len(run.provenance.activeTrackers))
	}
}

func TestNoteInputRedirectReadRoutesCustody(t *testing.T) {
	var nilRun *programRun
	nilRun.noteInputRedirectRead(nil, "")

	run := &programRun{}
	run.noteInputRedirectRead(nil, "")

	tracker := &opProvenanceTracker{}
	run.noteInputRedirectRead(tracker, "a.txt")
	if !slices.Equal(tracker.readPaths, []string{"a.txt"}) {
		t.Fatalf("tracker readPaths = %v, want [a.txt]", tracker.readPaths)
	}

	active := run.beginOpTracker()
	run.noteInputRedirectRead(nil, "b.txt")
	if !slices.Equal(active.readPaths, []string{"b.txt"}) {
		t.Fatalf("active tracker readPaths = %v, want [b.txt]", active.readPaths)
	}
	if run.provenance.pipedExternalOutput {
		t.Fatal("active tracker short-circuit must not mark piped external output")
	}

	store := newFakeProvenanceStore()
	store.seed("sess-1", "alpha.txt", "https://ext.example/a.txt")
	storeRun := &programRun{
		tc:      tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1", RootSessionID: "chat-9"}},
		custody: store,
	}
	storeRun.noteInputRedirectRead(nil, "alpha.txt")
	if !storeRun.provenance.pipedExternalOutput {
		t.Fatal("custody-backed redirect read must mark piped external output")
	}
	if !slices.Equal(storeRun.provenance.externalURLs, []string{"https://ext.example/a.txt"}) {
		t.Fatalf("externalURLs = %v, want [https://ext.example/a.txt]", storeRun.provenance.externalURLs)
	}
}

func TestWrapProducerStreamsCountsAndFinishes(t *testing.T) {
	run := &programRun{}
	tracker := run.beginOpTracker()
	var outBuf, errBuf bytes.Buffer
	streams := commandprogram.Streams{Output: &outBuf, Error: &errBuf}
	wrapped, finish := run.wrapProducerStreams(context.Background(), tracker,
		outputStreamClass{topLevel: true}, outputStreamClass{piped: true}, streams)
	if _, err := wrapped.Output.Write([]byte("hello")); err != nil {
		t.Fatalf("wrapped output write: %v", err)
	}
	if _, err := wrapped.Error.Write([]byte("oops")); err != nil {
		t.Fatalf("wrapped error write: %v", err)
	}
	finish()
	if len(run.provenance.activeTrackers) != 0 {
		t.Fatalf("activeTrackers after finish = %d, want 0", len(run.provenance.activeTrackers))
	}
}

// A producer's stream records source mappings only where its sink keeps them,
// so a producer can tell a sink that needs each record from one it may batch.
func TestProducerStreamRecordsMappingsOnlyForMappedSinks(t *testing.T) {
	run := &programRun{}
	stream := newProgramStream(t.Context(), 1024, &outputSpillAccount{}, testMappingMemory(t))
	defer stream.Close()
	var plain bytes.Buffer
	wrapped, finish := run.wrapProducerStreams(context.Background(), run.beginOpTracker(),
		outputStreamClass{topLevel: true}, outputStreamClass{piped: true}, commandprogram.Streams{Output: stream, Error: &plain})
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
	tracker.addReadPath("alpha.txt")
	run.finishOpTracker(context.Background(), tracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)

	if len(run.provenance.activeTrackers) != 0 {
		t.Fatalf("activeTrackers after finish = %d, want 0", len(run.provenance.activeTrackers))
	}
	if !run.provenance.directExternalOutput {
		t.Fatal("external stdout exchange must mark direct external output")
	}
	wantURLs := []string{"https://ext.example/dl.txt", "https://ext.example/a.txt"}
	if !slices.Equal(run.provenance.externalURLs, wantURLs) {
		t.Fatalf("externalURLs = %v, want %v", run.provenance.externalURLs, wantURLs)
	}
	if got := run.provenance.custodyFiles["dl.txt"].URLs; !slices.Equal(got, []string{"https://ext.example/dl.txt"}) {
		t.Fatalf("custodyFiles[dl.txt] = %v, want the exchange URLs", got)
	}
	if run.provenance.clearedFiles["local.txt"] != true {
		t.Fatalf("clearedFiles = %v, want local.txt cleared by non-external exchange", run.provenance.clearedFiles)
	}
}

func TestFinishOpTrackerRedirectFallback(t *testing.T) {
	run := &programRun{}
	tracker := run.beginOpTracker()
	redirect := outputStreamClass{redirectPath: "out.txt", redirectOperator: ">"}

	run.finishOpTracker(context.Background(), tracker, redirect, true, outputStreamClass{}, false)
	if run.provenance.clearedFiles["out.txt"] != true {
		t.Fatalf("clearedFiles = %v, want out.txt cleared by > redirect", run.provenance.clearedFiles)
	}

	run2 := &programRun{}
	run2.markPipedExternalOutput([]string{"https://piped.example/x.txt"})
	tracker2 := run2.beginOpTracker()
	run2.finishOpTracker(context.Background(), tracker2, redirect, true, outputStreamClass{}, false)
	if got := run2.provenance.custodyFiles["out.txt"].URLs; !slices.Equal(got, []string{"https://piped.example/x.txt"}) {
		t.Fatalf("custodyFiles[out.txt] = %v, want piped URLs attached", got)
	}

	run3 := &programRun{}
	tracker3 := run3.beginOpTracker()
	run3.finishOpTracker(context.Background(), tracker3, redirect, false, outputStreamClass{}, false)
	if _, ok := run3.provenance.clearedFiles["out.txt"]; ok {
		t.Fatal("silent redirect must not clear custody")
	}
}

func TestRouteExternalStreamClasses(t *testing.T) {
	run := &programRun{}
	run.routeExternalStream(outputStreamClass{}, evidence.ExternalContentFrom("https://x.example"))
	if run.provenance.directExternalOutput || run.provenance.pipedExternalOutput || len(run.provenance.custodyFiles) != 0 {
		t.Fatal("unclassified stream with URLs must not route anywhere")
	}

	run.routeExternalStream(outputStreamClass{topLevel: true}, evidence.ExternalContentFrom("https://x.example/top"))
	if !run.provenance.directExternalOutput || !slices.Equal(run.provenance.externalURLs, []string{"https://x.example/top"}) {
		t.Fatalf("top-level routing = direct:%v urls:%v", run.provenance.directExternalOutput, run.provenance.externalURLs)
	}

	run.routeExternalStream(outputStreamClass{redirectPath: "out.bin"}, evidence.ExternalContentFrom("https://x.example/bin"))
	if got := run.provenance.custodyFiles["out.bin"].URLs; !slices.Equal(got, []string{"https://x.example/bin"}) {
		t.Fatalf("redirect routing custody = %v", got)
	}

	run.routeExternalStream(outputStreamClass{piped: true}, evidence.ExternalContentFrom("https://x.example/pipe"))
	if !run.provenance.pipedExternalOutput {
		t.Fatal("piped routing must mark piped external output")
	}
}

func TestMarkUntrustedOutputDirectAndPiped(t *testing.T) {
	// Direct top-level untrusted output (e.g. sqlite3 reading web observation body).
	directRun := &programRun{}
	tDirect := directRun.beginOpTracker()
	MarkUntrustedOutput(withOpTracker(context.Background(), tDirect))
	directRun.finishOpTracker(context.Background(), tDirect, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)
	if !directRun.provenance.directExternalOutput {
		t.Fatal("direct untrusted record output must mark directExternalOutput")
	}

	// Piped untrusted output (e.g. sqlite3 ... | jq ...).
	pipedRun := &programRun{}
	tPiped := pipedRun.beginOpTracker()
	MarkUntrustedOutput(withOpTracker(context.Background(), tPiped))
	pipedRun.finishOpTracker(context.Background(), tPiped, outputStreamClass{piped: true}, true, outputStreamClass{}, false)
	if !pipedRun.provenance.pipedExternalOutput {
		t.Fatal("piped untrusted record output must mark pipedExternalOutput")
	}
}

// Record rows carry the mark without an address. A file they were saved to keeps
// it through a redirect, a copy and a later read, until it is replaced.
func TestSavedRecordRowsStayExternal(t *testing.T) {
	op := func(run *programRun, mark bool, out outputStreamClass, reads ...string) {
		tracker := run.beginOpTracker()
		if mark {
			MarkUntrustedOutput(withOpTracker(t.Context(), tracker))
		}
		for _, path := range reads {
			tracker.addReadPath(path)
		}
		run.finishOpTracker(t.Context(), tracker, out, true, outputStreamClass{}, false)
	}
	to := func(path string) outputStreamClass {
		return outputStreamClass{redirectPath: path, redirectOperator: ">"}
	}

	run := &programRun{}
	op(run, true, to("rows.txt"))
	op(run, false, to("derived.txt"), "rows.txt")
	if run.provenance.directExternalOutput || run.provenance.pipedExternalOutput {
		t.Fatal("a redirect alone showed the rows")
	}
	prov, err := (&ProgramRuntime{Provenance: noopProgramProvenance{}}).programHTTPProvenance(t.Context(), run, false)
	testutil.FailErr(t, "build provenance", err)
	if want := []string{"derived.txt", "rows.txt"}; !slices.Equal(prov.CustodyPaths, want) || len(prov.ObservedURLs) != 0 {
		t.Fatalf("custody = %v, addresses = %v, want %v and none", prov.CustodyPaths, prov.ObservedURLs, want)
	}

	op(run, false, to("rows.txt"))
	op(run, false, outputStreamClass{topLevel: true}, "rows.txt")
	if run.provenance.directExternalOutput {
		t.Fatal("a replaced file kept the mark")
	}
	op(run, false, outputStreamClass{topLevel: true}, "derived.txt")
	if !run.provenance.directExternalOutput {
		t.Fatal("printing the saved rows lost the mark")
	}

	piped := &programRun{}
	op(piped, true, outputStreamClass{piped: true})
	op(piped, false, to("piped.txt"))
	if !piped.provenance.custodyFiles["piped.txt"].Held {
		t.Fatal("rows saved through a pipe lost the mark")
	}
}

func TestCustodyFileStateAndLookup(t *testing.T) {
	run := &programRun{}
	run.addCustodyFile("", evidence.ExternalContentFrom("https://x.example"))
	run.addCustodyFile("f.txt", evidence.ExternalContent{})
	if len(run.provenance.custodyFiles) != 0 {
		t.Fatalf("empty-path/URL adds must be no-ops, got %v", run.provenance.custodyFiles)
	}

	run.addCustodyFile("f.txt", evidence.ExternalContentFrom("https://x.example/1"))
	run.addCustodyFile("f.txt", evidence.ExternalContentFrom("https://x.example/1", " https://x.example/2 "))
	if got := run.provenance.custodyFiles["f.txt"].URLs; !slices.Equal(got, []string{"https://x.example/1", "https://x.example/2"}) {
		t.Fatalf("custodyFiles[f.txt] = %v, want deduped trimmed URLs", got)
	}

	run.clearCustodyFile("")
	run.clearCustodyFile("f.txt")
	if _, ok := run.provenance.custodyFiles["f.txt"]; ok {
		t.Fatal("cleared file must leave custodyFiles")
	}
	if run.provenance.clearedFiles["f.txt"] != true {
		t.Fatal("cleared file must be recorded in clearedFiles")
	}
	run.addCustodyFile("f.txt", evidence.ExternalContentFrom("https://x.example/3"))
	if run.provenance.clearedFiles["f.txt"] {
		t.Fatal("re-adding custody must clear the cleared flag")
	}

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
	cleared.clearCustodyFile("alpha.txt")
	if got := mustLookupCustody(t, cleared, []string{"alpha.txt"}); len(got) != 0 {
		t.Fatalf("cleared path lookup = %v, want empty (cleared paths skip the store)", got)
	}
}

func TestNoteNativeFileMutationCustody(t *testing.T) {
	var nilRun *programRun
	applyFixtureCustody(t, nilRun, "rm", nil)

	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)
	store := newFakeProvenanceStore()
	store.seed("sess-1", "src.txt", "https://ext.example/src.txt")
	rmRun := &programRun{
		tc:      tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1"}},
		catalog: catalog,
		custody: store,
	}
	applyFixtureCustody(t, rmRun, "rm", []commandprogram.PathTarget{{Path: "src.txt"}})
	if rmRun.provenance.clearedFiles["src.txt"] != true {
		t.Fatal("rm must clear custody for the removed path")
	}

	cpRun := &programRun{
		tc:      tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1"}},
		catalog: catalog,
		custody: store,
	}
	applyFixtureCustody(t, cpRun, "cp", []commandprogram.PathTarget{
		{Path: "src.txt"}, {Path: "copy.txt", Write: true},
	})
	if got := cpRun.provenance.custodyFiles["copy.txt"].URLs; !slices.Equal(got, []string{"https://ext.example/src.txt"}) {
		t.Fatalf("cp custody = %v, want source URLs carried to the destination", got)
	}

	applyFixtureCustody(t, cpRun, "mv", []commandprogram.PathTarget{
		{Path: "copy.txt"}, {Path: "moved.txt", Write: true},
	})
	if got := cpRun.provenance.custodyFiles["moved.txt"].URLs; !slices.Equal(got, []string{"https://ext.example/src.txt"}) {
		t.Fatalf("mv custody = %v, want source URLs carried to the destination", got)
	}
	if cpRun.provenance.clearedFiles["copy.txt"] != true {
		t.Fatal("mv must clear custody at the source path")
	}

	applyFixtureCustody(t, cpRun, "cp", []commandprogram.PathTarget{
		{Path: "clean.txt"}, {Path: "fresh.txt", Write: true},
	})
	if cpRun.provenance.clearedFiles["fresh.txt"] != true {
		t.Fatal("cp from a clean source must clear destination custody")
	}

	applyFixtureCustody(t, cpRun, "cp", []commandprogram.PathTarget{
		{Path: "one.txt"}, {Path: "two.txt"}, {Path: "three.txt"},
	})
	if cpRun.provenance.clearedFiles["three.txt"] != true {
		t.Fatal("multi-target cp without write flags must treat the last path as destination")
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
	content, err := run.lookupCustody(t.Context(), paths)
	testutil.FailErr(t, "look up custody", err)
	return content.URLs
}

func applyFixtureCustody(t *testing.T, run *programRun, action string, targets []commandprogram.PathTarget) {
	t.Helper()
	plan, err := run.prepareNativeFileCustody(t.Context(), action, targets)
	testutil.FailErr(t, "prepare file custody", err)
	plan.apply(run)
}

func TestCopyAndMoveRequireSourceCustodyBeforeChangingDestination(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)
	for _, action := range []string{"cp", "mv"} {
		t.Run(action, func(t *testing.T) {
			fault := errors.New("custody store unavailable")
			store := newFakeProvenanceStore()
			store.lookupErr = fault
			run := &programRun{tc: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "worker"}}, catalog: catalog, custody: store}
			run.addCustodyFile("destination", evidence.ExternalContentFrom("https://example.invalid/previous"))
			targets := []commandprogram.PathTarget{{Path: "source"}, {Path: "destination", Write: true}}
			result, err := run.invokeWithFileCustody(t.Context(), action, targets, func() (toolcontract.ProducerResult, error) {
				t.Fatal("file operation started without source custody")
				return toolcontract.ProducerResult{}, nil
			})
			if result.EffectCertainty != toolcontract.EffectNone || !errors.Is(err, fault) || run.provenance.clearedFiles["destination"] || len(run.provenance.custodyFiles["destination"].URLs) != 1 {
				t.Fatalf("failed custody lookup altered destination: %v", err)
			}
		})
	}
}
