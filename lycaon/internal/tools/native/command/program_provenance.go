package command

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type programCustodyReader interface {
	ExternalCustody(ctx context.Context, sessionID, projectDir, excludeWrite string) (evidence.RecordedOrigins, error)
	EvidenceVersion(ctx context.Context, sessionID, excludeWrite string) (evidence.CustodyVersion, error)
}

type ProgramProvenance interface {
	BeginProgramPublication(ctx context.Context, sessionID, programID string) error
	AbandonProgramPublication(ctx context.Context, sessionID, programID string) error
	RecordProgramPublicationFallback(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error
	CommitProgramHTTPProvenance(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) (string, error)
	StageProgramPublication(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error
	CommitProgramPublication(ctx context.Context, sessionID, programID string) error
	MarkProgramPublicationDamaged(ctx context.Context, sessionID, programID, damagedError string) error
	MarkProgramPublicationMaterialized(ctx context.Context, sessionID, programID string) error
	RecoverDirectWrites(ctx context.Context) error
	ListRecoverableProgramPublications(ctx context.Context, afterProgramID string, limit int) ([]evidence.ProgramPublicationKey, error)
	programCustodyReader
}

type programProvenanceState struct {
	mu                   sync.Mutex
	directExternalOutput bool
	externalURLs         []string
	origins              fileOrigins
	areasOnce            sync.Once
	areas                [2]projectroot.SessionAreas
	storedMu             sync.Mutex
	stored               evidence.RecordedOrigins
	storedVersions       map[string]evidence.CustodyVersion
	storedSeqs           map[string]int
	custodyErr           error
	fallback             programFallbackRecorder
	directWriteID        string
	printedPages         []evidence.DeliveredPage
	pipeEdges            map[any]pipeStageDisposition
	announcedMu          sync.Mutex
	announced            map[announcedOriginKey]evidence.ExternalContent
}

type announcedOriginKey struct {
	path   string
	folder bool
}

type opProvenanceTracker struct {
	mu        sync.Mutex
	exchanges []evidence.ExchangeProvenance
	// origins is external content the op has read from files, pipes, records, or
	// the network; what it received from them may be in anything it writes.
	origins evidence.ExternalContent
	// unchecked are files whose origin is known from the record already loaded.
	// recheck looks them up in the current one before anybody uses origins.
	unchecked map[string]struct{}
	recheck   func(paths []string) evidence.ExternalContent
	recheckMu sync.Mutex
	// inPipe is the upstream pipe this op reads from, if any.
	inPipe originPipeReader
	// beforeOnce captures the pre-write custody snapshot once when the op
	// begins, shared by both file changes and downloads.
	beforeOnce   sync.Once
	beforeStored evidence.RecordedOrigins
	beforeSeqs   map[string]int
	beforeErr    error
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

// MarkUntrustedOutput marks the active command operation's output as carrying
// untrusted content (for example, a record query that fetched an untrusted row
// with an untrusted column in its read set), carrying the mark through
// pipelines into the enclosing program's provenance.
func MarkUntrustedOutput(ctx context.Context) {
	t := opTrackerFromContext(ctx)
	if t == nil {
		return
	}
	t.addOrigins(evidence.ExternalContent{Held: true})
}

func (t *opProvenanceTracker) addExchange(ex evidence.ExchangeProvenance) {
	if t == nil {
		return
	}
	if ex.AnyOutput {
		if ex.External {
			t.addOrigins(evidence.ExternalContent{Held: true, URLs: ex.ObservedURLs})
		}
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.exchanges = append(t.exchanges, ex)
}

// addOrigins records external content the op has read from files, records, or the network.
func (t *opProvenanceTracker) addOrigins(content evidence.ExternalContent) {
	if t == nil || !content.Held {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.origins.Add(content)
}

func (t *opProvenanceTracker) addUnchecked(path string, recheck func(paths []string) evidence.ExternalContent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unchecked == nil {
		t.unchecked = map[string]struct{}{}
	}
	t.unchecked[path], t.recheck = struct{}{}, recheck
}

// recheckReads returns once every read so far is checked, also by another caller.
func (t *opProvenanceTracker) recheckReads() {
	t.recheckMu.Lock()
	defer t.recheckMu.Unlock()
	t.mu.Lock()
	unchecked, recheck := t.unchecked, t.recheck
	t.unchecked = nil
	t.mu.Unlock()
	if len(unchecked) > 0 {
		t.addOrigins(recheck(slices.Collect(maps.Keys(unchecked))))
	}
}

func (t *opProvenanceTracker) setInputPipe(p originPipeReader) {
	if t == nil || p == nil {
		return
	}
	t.mu.Lock()
	t.inPipe = p
	t.mu.Unlock()
}

// contentOrigins is where the content came from that the operation has read from
// files, an upstream pipe, records, or received itself. It may be in anything that the
// operation writes.
func (t *opProvenanceTracker) contentOrigins() evidence.ExternalContent {
	if t == nil {
		return evidence.ExternalContent{}
	}
	t.recheckReads()
	t.mu.Lock()
	content := t.origins.Clone()
	inPipe := t.inPipe
	t.mu.Unlock()
	if inPipe != nil {
		if held, urls := inPipe.Origins(); held {
			content.Add(evidence.ExternalContent{Held: true, URLs: urls})
		}
	}
	return content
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

// normalizeProvenancePath is the one name that a file's origin is recorded and
// looked up under, in a worker's copy of the project as in the project.
func (r *programRun) normalizeProvenancePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	// Readers name the session's own folders by area, wherever these are.
	for _, areas := range r.sessionAreas() {
		if address, ok := areas.DisplayAbs(path, "@"); ok {
			return address
		}
	}
	if root, rel, ok := r.tc.SourceLocation(path); ok && !root.External {
		return projectroot.DisplayPath(r.tc.Source.Roots, r.tc.Source.ActiveRootID, root.ID, rel)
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

// recordReadPath gives the operation the origin of a file it reads. A walk reads
// many files, so the store is asked for newer records once for all of them, when
// the origins are used.
func (r *programRun) recordReadPath(ctx context.Context, tracker *opProvenanceTracker, normPath string) {
	if r == nil || tracker == nil || normPath == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	stored, err := r.loadedCustody(ctx)
	if err != nil {
		tracker.addOrigins(unreadOrigin)
		return
	}
	tracker.addOrigins(r.provenance.origins.of(normPath, stored))
	tracker.addUnchecked(normPath, func(paths []string) evidence.ExternalContent {
		content, err := r.lookupCustody(ctx, paths)
		if err != nil {
			return unreadOrigin
		}
		return content
	})
}

// unreadOrigin stands for a record that cannot be read. A read can still deliver
// its bytes. A write needs the record and refuses by itself before it changes a file.
var unreadOrigin = evidence.ExternalContent{Held: true}

func (r *programRun) observeProvenanceFileRead(ctx context.Context, path string) {
	if r == nil {
		return
	}
	norm := r.normalizeProvenancePath(path)
	if norm == "" {
		return
	}
	r.recordReadPath(ctx, opTrackerFromContext(ctx), norm)
}

func (r *programRun) beginOpTracker() *opProvenanceTracker {
	return &opProvenanceTracker{}
}

// captureBeforeCustody reads the operation's pre-write custody snapshot once
// and stores it on tracker for both file changes and downloads.
func (r *programRun) captureBeforeCustody(ctx context.Context, tracker *opProvenanceTracker) (evidence.RecordedOrigins, map[string]int, error) {
	if r == nil {
		return nil, nil, nil
	}
	if tracker == nil {
		return r.storedCustody(ctx)
	}
	tracker.beforeOnce.Do(func() {
		tracker.beforeStored, tracker.beforeSeqs, tracker.beforeErr = r.storedCustody(ctx)
	})
	return tracker.beforeStored, tracker.beforeSeqs, tracker.beforeErr
}

// observeSources lets an operation report what it reads, receives and changes.
func (r *programRun) observeSources(ctx context.Context, tracker *opProvenanceTracker) context.Context {
	// File changes consult this snapshot, including any read failure.
	r.captureBeforeCustody(ctx, tracker)
	changes := r.fileChangeObserver(ctx, tracker)
	ctx = withOpTracker(ctx, tracker)
	ctx = evidence.WithExchangeProvenanceObserver(ctx, tracker.addExchange)
	ctx = evidence.WithContentReadObserver(ctx, func(path string) { r.recordReadPath(ctx, tracker, r.normalizeProvenancePath(path)) })
	ctx = evidence.WithContentOriginsReader(ctx, tracker.contentOrigins)
	ctx = evidence.WithUnpackFilesObserver(ctx, r.unpackFilesObserver(ctx))
	return evidence.WithFileChangeObserver(ctx, changes)
}

func (r *programRun) wrapProducerStreams(ctx context.Context, tracker *opProvenanceTracker, outClass, errClass outputStreamClass, streams commandprogram.Streams) (commandprogram.Streams, func()) {
	inPipe := pipeIdentityOf(streams.Input)
	outPipe := pipeIdentityOf(locatedRoot(streams.Output))
	if tr, ok := streams.Input.(*trackedInputReader); ok && tr.tracker == nil {
		streams.Input = &trackedInputReader{
			ReadCloser: tr.ReadCloser,
			run:        tr.run,
			tracker:    tracker,
			path:       tr.path,
		}
	}
	tracker.setInputPipe(originPipeFromReader(streams.Input))
	var outCounter, errCounter *countingStreamWriter
	streams.Output, outCounter = countProducerStream(streams.Output, outClass.pipe, tracker)
	streams.Error, errCounter = countProducerStream(streams.Error, errClass.pipe, tracker)
	return streams, func() {
		r.recordPipeStage(inPipe, outPipe, outClass, outCounter)
		r.finishOpTracker(ctx, tracker, outClass, outCounter.bytes.Load() > 0, errClass, errCounter.bytes.Load() > 0)
	}
}

func (r *programRun) recordPipeStage(inPipe, outPipe any, outClass outputStreamClass, outCounter *countingStreamWriter) {
	if r == nil || inPipe == nil || outCounter == nil {
		return
	}
	edge := pipeStageDisposition{
		nextPipe:   outPipe,
		projected:  outCounter.snapshotRecordMappings(),
		redirected: outClass.redirect != nil,
		topLevel:   outClass.topLevel,
	}
	r.provenance.mu.Lock()
	if r.provenance.pipeEdges == nil {
		r.provenance.pipeEdges = map[any]pipeStageDisposition{}
	}
	r.provenance.pipeEdges[inPipe] = edge
	r.provenance.mu.Unlock()
}

func (r *programRun) snapshotPipeEdges() map[any]pipeStageDisposition {
	if r == nil {
		return nil
	}
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	if len(r.provenance.pipeEdges) == 0 {
		return nil
	}
	out := make(map[any]pipeStageDisposition, len(r.provenance.pipeEdges))
	for k, v := range r.provenance.pipeEdges {
		out[k] = v
	}
	return out
}

func (r *programRun) finishOpTracker(ctx context.Context, tracker *opProvenanceTracker, outClass outputStreamClass, outWrote bool, errClass outputStreamClass, errWrote bool) {
	if r == nil || tracker == nil {
		return
	}

	tracker.mu.Lock()
	exchanges := append([]evidence.ExchangeProvenance(nil), tracker.exchanges...)
	tracker.mu.Unlock()

	for _, ex := range exchanges {
		if ex.Page != nil && outClass.topLevel {
			r.provenance.mu.Lock()
			r.provenance.printedPages = append(r.provenance.printedPages, *ex.Page)
			r.provenance.mu.Unlock()
		}
		if !ex.External {
			continue
		}
		content := evidence.ExternalContent{Held: true, URLs: ex.ObservedURLs}
		for _, f := range ex.JoinedFiles {
			r.provenance.origins.add(r.normalizeProvenancePath(f), content, false)
		}
		for _, dir := range ex.WrittenTrees {
			r.provenance.origins.add(r.normalizeProvenancePath(dir), content, true)
		}
		if ex.WroteStdout {
			r.routeExternalStream(outClass, content)
		}
		if ex.WroteStderr {
			r.routeExternalStream(errClass, content)
		}
	}

	// What the op read or received itself reaches whichever streams it wrote.
	streamContent := tracker.contentOrigins()
	if streamContent.Held {
		if outWrote {
			r.routeExternalStream(outClass, streamContent)
		}
		if errWrote {
			r.routeExternalStream(errClass, streamContent)
		}
	}
}

func (r *programRun) routeExternalStream(cls outputStreamClass, content evidence.ExternalContent) {
	if !content.Held {
		return
	}
	switch {
	case cls.topLevel:
		r.markDirectExternalOutput(content.URLs)
	case cls.redirect != nil:
		cls.redirect.addOrigin(content)
	case cls.pipe != nil:
		cls.pipe.AddOrigins(content.Held, content.URLs)
	}
}

func (r *programRun) markDirectExternalOutput(urls []string) {
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	r.provenance.directExternalOutput = true
	r.provenance.externalURLs = appendUniqueProvenanceStrings(r.provenance.externalURLs, urls...)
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

func (run *programRun) programHTTPProvenance(ctx context.Context) (evidence.ProgramHTTPProvenance, error) {
	if err := run.custodyError(); err != nil {
		return evidence.ProgramHTTPProvenance{}, err
	}
	origins, err := run.provenance.origins.changes(func() (evidence.RecordedOrigins, error) {
		stored, _, err := run.storedCustody(context.WithoutCancel(ctx))
		return stored, err
	})
	if err != nil {
		return evidence.ProgramHTTPProvenance{}, err
	}
	prov := evidence.ProgramHTTPProvenance{ProgramID: run.root.Identity.ProgramID, Origins: origins}
	run.provenance.mu.Lock()
	defer run.provenance.mu.Unlock()
	if run.provenance.directExternalOutput {
		prov.UntrustedContent = true
		prov.ObservedURLs = slices.Clone(run.provenance.externalURLs)
	}
	return prov, nil
}

// TrackSources follows the origin of what a tool outside a program reads and
// writes, by the same rules as one operation of a program. Stored origins are
// read once before any effect; if they cannot be read, the call does not start.
func (r *ProgramRuntime) TrackSources(ctx context.Context, tool string, tc tools.ToolContext) (context.Context, func() error, error) {
	if r == nil || r.Provenance == nil {
		return ctx, func() error { return nil }, nil
	}
	run := &programRun{tc: tc, custody: r.Provenance}
	run.provenance.fallback = r.Provenance
	run.provenance.directWriteID = uuid.NewString()
	tracker := run.beginOpTracker()
	observed := run.observeSources(ctx, tracker)
	if tracker.beforeErr != nil {
		return ctx, nil, unreadableOrigins(ctx, tracker.beforeErr)
	}
	return observed, func() error {
		endCtx := context.WithoutCancel(ctx)
		run.finishOpTracker(endCtx, tracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)
		prov, err := run.programHTTPProvenance(endCtx)
		if err != nil {
			return fmt.Errorf("read the origins of what %s used: %w", tool, err)
		}
		prov.DirectWriteID = run.provenance.directWriteID
		prov.Tool = tool
		_, err = r.Provenance.CommitProgramHTTPProvenance(endCtx, evidence.ProgramProvenanceTarget{
			SessionID: tc.Identity.SessionID, ChatSessionID: tc.ChatSessionID(), ProjectDir: run.projectDir(),
		}, prov)
		if err != nil {
			return fmt.Errorf("record the origins of what %s wrote: %w", tool, err)
		}
		return nil
	}, nil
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
