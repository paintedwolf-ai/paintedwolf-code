package command

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type programCustodyReader interface {
	ExternalCustody(ctx context.Context, sessionID, projectDir string) (evidence.RecordedOrigins, error)
}

type ProgramProvenance interface {
	BeginProgramPublication(ctx context.Context, sessionID, programID string) error
	CommitProgramHTTPProvenance(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) (string, error)
	StageProgramPublication(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error
	CommitProgramPublication(ctx context.Context, sessionID, programID string) error
	MarkProgramPublicationMaterialized(ctx context.Context, sessionID, programID string) error
	ListRecoverableProgramPublications(ctx context.Context, afterProgramID string, limit int) ([]evidence.ProgramPublicationKey, error)
	programCustodyReader
}

type programProvenanceState struct {
	mu                   sync.Mutex
	directExternalOutput bool
	pipedExternalOutput  bool
	externalURLs         []string
	origins              fileOrigins
	areasOnce            sync.Once
	areas                [2]projectroot.SessionAreas
	activeTrackers       []*opProvenanceTracker
	custodyErr           error
	printedPages         []evidence.DeliveredPage
}

type opProvenanceTracker struct {
	mu        sync.Mutex
	exchanges []evidence.ExchangeProvenance
	readPaths []string
	// networkURLs are destinations a program the op ran has reached;
	// what it read from them may be in anything it wrote.
	networkURLs []string
}

type opTrackerContextKey struct{}

func withOpTracker(ctx context.Context, t *opProvenanceTracker) context.Context {
	if t == nil {
		return ctx
	}
	return context.WithValue(ctx, opTrackerContextKey{}, t)
}

func opTrackerFromContext(ctx context.Context) *opProvenanceTracker {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(opTrackerContextKey{}).(*opProvenanceTracker)
	return t
}

func (t *opProvenanceTracker) addExchange(ex evidence.ExchangeProvenance) {
	if t == nil {
		return
	}
	if ex.AnyOutput {
		if ex.External {
			t.addNetworkRead(ex.ObservedURLs)
		}
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.exchanges = append(t.exchanges, ex)
}

// addNetworkRead records destinations a program the op ran has reached.
func (t *opProvenanceTracker) addNetworkRead(urls []string) {
	if t == nil || len(urls) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.networkURLs = appendUniqueProvenanceStrings(t.networkURLs, urls...)
}

// contentOrigins is where the content came from that the operation has read from
// files, or received itself. It may be in anything that the operation writes.
func (t *opProvenanceTracker) contentOrigins(lookup func(paths []string) ([]string, error)) ([]string, error) {
	t.mu.Lock()
	readPaths, networkURLs := slices.Clone(t.readPaths), slices.Clone(t.networkURLs)
	t.mu.Unlock()
	urls, err := lookup(readPaths)
	return appendUniqueProvenanceStrings(urls, networkURLs...), err
}

func (t *opProvenanceTracker) addReadPath(path string) {
	if t == nil || path == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !slices.Contains(t.readPaths, path) {
		t.readPaths = append(t.readPaths, path)
	}
}

func (r *programRun) projectDir() string {
	if r == nil {
		return ""
	}
	for _, attached := range r.tc.Source.Roots {
		if attached.ID == r.tc.Source.ActiveRootID && attached.Path != "" {
			return attached.Path
		}
	}
	if len(r.tc.Source.Roots) > 0 {
		return r.tc.Source.Roots[0].Path
	}
	return ""
}

func (r *programRun) normalizeProvenancePath(root, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	display := path
	if root != "" {
		for _, attached := range r.tc.Source.Roots {
			if attached.ID == root {
				display = filepath.Join(attached.Path, filepath.FromSlash(path))
				break
			}
		}
	}
	// Readers name the session's own folders by area, wherever these are.
	for _, areas := range r.sessionAreas() {
		if address, ok := areas.DisplayAbs(display, "@"); ok {
			return address
		}
	}
	roots := r.tc.Source.Roots
	if abs, ref, err := projectroot.ResolveAbs(roots, r.tc.Source.ActiveRootID, display); err == nil && !ref.External {
		return projectroot.Qualify(roots, r.tc.Source.ActiveRootID, ref, abs)
	}
	return filepath.ToSlash(filepath.Clean(path))
}

// sessionAreas is the session's folders as given and with links resolved. A
// path itself is not resolved, because it may name a link.
func (r *programRun) sessionAreas() [2]projectroot.SessionAreas {
	r.provenance.areasOnce.Do(func() {
		given := projectroot.SessionAreas{Scratch: r.tc.Host.SessionScratchDir, Output: r.tc.Host.SessionOutputDir}
		r.provenance.areas = [2]projectroot.SessionAreas{given, canonicalSessionAreas(r.tc)}
	})
	return r.provenance.areas
}

func (r *programRun) observeProvenanceFileRead(ctx context.Context, root, path string) {
	if r == nil {
		return
	}
	norm := r.normalizeProvenancePath(root, path)
	if norm == "" {
		return
	}
	if t := opTrackerFromContext(ctx); t != nil {
		t.addReadPath(norm)
	}
	r.provenance.mu.Lock()
	if n := len(r.provenance.activeTrackers); n > 0 {
		r.provenance.activeTrackers[n-1].addReadPath(norm)
	}
	r.provenance.mu.Unlock()
}

func (r *programRun) noteInputRedirectRead(tracker *opProvenanceTracker, normPath string) {
	if r == nil || normPath == "" {
		return
	}
	if tracker != nil {
		tracker.addReadPath(normPath)
	}
	r.provenance.mu.Lock()
	if n := len(r.provenance.activeTrackers); n > 0 {
		r.provenance.activeTrackers[n-1].addReadPath(normPath)
		r.provenance.mu.Unlock()
		return
	}
	r.provenance.mu.Unlock()
	urls, err := r.lookupCustodyURLs(context.Background(), []string{normPath})
	if err != nil {
		r.recordCustodyError(err)
		return
	}
	if len(urls) > 0 {
		r.markPipedExternalOutput(urls)
	}
}

func (r *programRun) beginOpTracker() *opProvenanceTracker {
	t := &opProvenanceTracker{}
	r.provenance.mu.Lock()
	r.provenance.activeTrackers = append(r.provenance.activeTrackers, t)
	r.provenance.mu.Unlock()
	return t
}

// observeSources lets an operation report what it reads, receives and changes.
func (r *programRun) observeSources(ctx context.Context, tracker *opProvenanceTracker) context.Context {
	changes := r.fileChangeObserver(ctx, tracker)
	ctx = withOpTracker(ctx, tracker)
	ctx = evidence.WithExchangeProvenanceObserver(ctx, tracker.addExchange)
	ctx = evidence.WithContentReadObserver(ctx, func(path string) { tracker.addReadPath(r.normalizeProvenancePath("", path)) })
	return evidence.WithFileChangeObserver(ctx, changes)
}

func (r *programRun) wrapProducerStreams(ctx context.Context, tracker *opProvenanceTracker, outClass, errClass outputStreamClass, streams commandprogram.Streams) (commandprogram.Streams, func()) {
	var outCounter, errCounter *countingStreamWriter
	streams.Output, outCounter = countProducerStream(streams.Output)
	streams.Error, errCounter = countProducerStream(streams.Error)
	return streams, func() {
		r.finishOpTracker(ctx, tracker, outClass, outCounter.bytes.Load() > 0, errClass, errCounter.bytes.Load() > 0)
	}
}

func (r *programRun) finishOpTracker(ctx context.Context, tracker *opProvenanceTracker, outClass outputStreamClass, outWrote bool, errClass outputStreamClass, errWrote bool) {
	if r == nil || tracker == nil {
		return
	}
	r.provenance.mu.Lock()
	for i := len(r.provenance.activeTrackers) - 1; i >= 0; i-- {
		if r.provenance.activeTrackers[i] == tracker {
			r.provenance.activeTrackers = append(r.provenance.activeTrackers[:i], r.provenance.activeTrackers[i+1:]...)
			break
		}
	}
	r.provenance.mu.Unlock()

	tracker.mu.Lock()
	exchanges := append([]evidence.ExchangeProvenance(nil), tracker.exchanges...)
	tracker.mu.Unlock()

	var opExternalURLs []string
	for _, ex := range exchanges {
		if ex.Page != nil && outClass.topLevel {
			r.provenance.mu.Lock()
			r.provenance.printedPages = append(r.provenance.printedPages, *ex.Page)
			r.provenance.mu.Unlock()
		}
		if !ex.External || len(ex.ObservedURLs) == 0 {
			for _, f := range ex.WrittenFiles {
				r.provenance.origins.replace(r.normalizeProvenancePath("", f), nil, false)
			}
			continue
		}
		opExternalURLs = appendUniqueProvenanceStrings(opExternalURLs, ex.ObservedURLs...)
		for _, f := range ex.WrittenFiles {
			r.provenance.origins.replace(r.normalizeProvenancePath("", f), ex.ObservedURLs, false)
		}
		for _, f := range ex.JoinedFiles {
			r.provenance.origins.add(r.normalizeProvenancePath("", f), ex.ObservedURLs, false)
		}
		for _, dir := range ex.WrittenTrees {
			r.provenance.origins.add(r.normalizeProvenancePath("", dir), ex.ObservedURLs, true)
		}
		if ex.WroteStdout {
			r.routeExternalStream(outClass, ex.ObservedURLs)
		}
		if ex.WroteStderr {
			r.routeExternalStream(errClass, ex.ObservedURLs)
		}
	}

	// What the op read or received itself reaches whichever streams it wrote.
	streamURLs, err := tracker.contentOrigins(func(paths []string) ([]string, error) { return r.lookupCustodyURLs(ctx, paths) })
	if err != nil {
		r.recordCustodyError(err)
		return
	}
	if len(streamURLs) > 0 {
		if outWrote {
			r.routeExternalStream(outClass, streamURLs)
		}
		if errWrote {
			r.routeExternalStream(errClass, streamURLs)
		}
	}

	if outClass.redirect != nil && len(opExternalURLs) == 0 && len(streamURLs) == 0 && outWrote {
		outClass.redirect.addOrigin(r.pipedExternalURLs())
	}
}

func (r *programRun) routeExternalStream(cls outputStreamClass, urls []string) {
	if len(urls) == 0 {
		return
	}
	switch {
	case cls.topLevel:
		r.markDirectExternalOutput(urls)
	case cls.redirect != nil:
		cls.redirect.addOrigin(urls)
	case cls.piped:
		r.markPipedExternalOutput(urls)
	}
}

func (r *programRun) markDirectExternalOutput(urls []string) {
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	r.provenance.directExternalOutput = true
	r.provenance.externalURLs = appendUniqueProvenanceStrings(r.provenance.externalURLs, urls...)
}

func (r *programRun) markPipedExternalOutput(urls []string) {
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	r.provenance.pipedExternalOutput = true
	r.provenance.externalURLs = appendUniqueProvenanceStrings(r.provenance.externalURLs, urls...)
}

func (r *programRun) pipedExternalURLs() []string {
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	if !r.provenance.pipedExternalOutput {
		return nil
	}
	return append([]string(nil), r.provenance.externalURLs...)
}

func (r *programRun) recordCustodyError(err error) {
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	if r.provenance.custodyErr == nil {
		r.provenance.custodyErr = err
	}
}

func (r *programRun) custodyError() error {
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	return r.provenance.custodyErr
}

func (r *ProgramRuntime) programHTTPProvenance(ctx context.Context, run *programRun, hasModelVisibleOutput bool) (evidence.ProgramHTTPProvenance, error) {
	if err := run.custodyError(); err != nil {
		return evidence.ProgramHTTPProvenance{}, err
	}
	origins, err := run.provenance.origins.changes(func() (evidence.RecordedOrigins, error) {
		return run.storedCustodyFrom(context.WithoutCancel(ctx), r.Provenance)
	})
	if err != nil {
		return evidence.ProgramHTTPProvenance{}, err
	}
	prov := evidence.ProgramHTTPProvenance{ProgramID: run.root.Identity.ProgramID, Origins: origins}
	run.provenance.mu.Lock()
	defer run.provenance.mu.Unlock()
	if run.provenance.directExternalOutput || (run.provenance.pipedExternalOutput && hasModelVisibleOutput) {
		prov.UntrustedContent = true
		prov.ObservedURLs = slices.Clone(run.provenance.externalURLs)
	}
	return prov, nil
}

func appendUniqueProvenanceStrings(dst []string, values ...string) []string {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || slices.Contains(dst, v) {
			continue
		}
		dst = append(dst, v)
	}
	return dst
}

func (r *programRun) statePrintedPages() {
	r.provenance.mu.Lock()
	pages := append([]evidence.DeliveredPage(nil), r.provenance.printedPages...)
	r.provenance.mu.Unlock()
	out := r.tc.Effects.Out
	if len(pages) == 0 || out == nil || !r.tc.Turn.TurnToolPlan.Addressable("fetch_url") {
		return
	}
	out.WithLock(func(out *tools.ToolInvocationOut) {
		for _, page := range pages {
			out.Facts = out.Facts.WithFeedback(policycode.HttpRequestWebPage, map[string]any{
				"host":         page.Host,
				"bytes":        strconv.FormatInt(page.Bytes, 10),
				"content_type": page.ContentType,
			}, &api.FeedbackSubject{Kind: "host", ID: page.Host})
		}
	})
}
