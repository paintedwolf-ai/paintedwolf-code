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
	ExternalCustody(ctx context.Context, sessionID, excludeWrite string) (evidence.RecordedOrigins, error)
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
	storedRev            uint64
	readableCacheMu      sync.Mutex
	readableCache        map[string]evidence.ExternalContent
	readableCacheRev     [2]uint64
	custodyErr           error
	fallback             programFallbackRecorder
	directWriteID        string
	printedPages         []evidence.DeliveredPage
	pipeEdges            map[any]pipeStageDisposition
	announcedMu          sync.Mutex
	announced            map[announcedOriginKey]evidence.ExternalContent
}

type announcedOriginKey struct {
	file   evidence.OriginFile
	folder bool
}

type opProvenanceTracker struct {
	mu        sync.Mutex
	exchanges []evidence.ExchangeProvenance
	// origins is external content the op has read from files, pipes, records, or
	// the network; what it received from them may be in anything it writes.
	origins evidence.ExternalContent
	// readable is external content held in folders an external program can read.
	// The host cannot see which files the program opened, so readable travels
	// with what the program prints, pipes on, or redirects into $scratch or
	// $output, but does not mark files redirected into the project.
	readable evidence.ExternalContent
	// unchecked are files whose origin is known from the record already loaded.
	// recheck looks them up in the current one before anybody uses origins.
	unchecked map[evidence.OriginFile]struct{}
	recheck   func(files []evidence.OriginFile) evidence.ExternalContent
	recheckMu sync.Mutex
	// enclosed is external content that operations run by this one wrote into
	// its output.
	enclosed evidence.ExternalContent
	// inputs are the streams this op reads from.
	inputs []originPipeReader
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

// withoutOpTracker starts a job: its output is its own, not part of what the
// operation that started it writes.
func withoutOpTracker(ctx context.Context) context.Context {
	return context.WithValue(ctx, opTrackerContextKey{}, (*opProvenanceTracker)(nil))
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

// addReadableOrigins records external content held in folders an external
// process can read.
func (t *opProvenanceTracker) addReadableOrigins(content evidence.ExternalContent) {
	if t == nil || !content.Held {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.readable.Add(content)
}

func (t *opProvenanceTracker) readableOrigins() evidence.ExternalContent {
	if t == nil {
		return evidence.ExternalContent{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.readable.Clone()
}

// streamOrigins is the content that may appear in what the op prints or pipes on.
func (t *opProvenanceTracker) streamOrigins() evidence.ExternalContent {
	content := t.contentOrigins()
	content.Add(t.readableOrigins())
	return content
}

func (t *opProvenanceTracker) addUnchecked(file evidence.OriginFile, recheck func(files []evidence.OriginFile) evidence.ExternalContent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unchecked == nil {
		t.unchecked = map[evidence.OriginFile]struct{}{}
	}
	t.unchecked[file], t.recheck = struct{}{}, recheck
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
	t.inputs = append(t.inputs, p)
	t.mu.Unlock()
}

// AddOrigins takes what an operation run by this one wrote into its output.
func (t *opProvenanceTracker) AddOrigins(held bool, urls []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.enclosed.Add(evidence.ExternalContent{Held: held, URLs: urls})
}

// contentOrigins is where the content came from that may be in anything that
// the operation writes.
func (t *opProvenanceTracker) contentOrigins() evidence.ExternalContent {
	content := t.readOrigins()
	if t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		content.Add(t.enclosed)
	}
	return content
}

// readOrigins is where the content came from that the operation has read from
// files, its input streams, records, or received itself.
func (t *opProvenanceTracker) readOrigins() evidence.ExternalContent {
	if t == nil {
		return evidence.ExternalContent{}
	}
	t.recheckReads()
	t.mu.Lock()
	content := t.origins.Clone()
	inputs := slices.Clone(t.inputs)
	t.mu.Unlock()
	for _, input := range inputs {
		if held, urls := input.Origins(); held {
			content.Add(evidence.ExternalContent{Held: true, URLs: urls})
		}
	}
	return content
}

// originFile names the file whose origin is recorded and looked up, in a worker's
// copy of the project as in the project.
func (r *programRun) originFile(path string) evidence.OriginFile {
	path = strings.TrimSpace(path)
	if path == "" {
		return evidence.OriginFile{}
	}
	if _, _, ok := projectroot.SessionAddress(path); ok {
		return r.sessionFile(path)
	}
	for _, area := range r.sessionAreas() {
		if address, ok := area.DisplayAbs(path, "@"); ok {
			return r.sessionFile(address)
		}
	}
	if root, rel, ok := r.tc.SourceLocation(path); ok && !root.External && !root.Outside {
		return evidence.FileInRoot(root.ID, rel)
	}
	if !filepath.IsAbs(path) {
		return evidence.FileInRoot("", filepath.Clean(path))
	}
	return evidence.FileOutside(path)
}

func (r *programRun) sessionFile(address string) evidence.OriginFile {
	areas := r.sessionAreas()
	abs := evidence.AreaPath(areas[1], address)
	if abs == "" {
		abs = evidence.AreaPath(areas[0], address)
	}
	return evidence.FileInSession(r.tc.Identity.SessionID, address, abs)
}

// sessionAreas is the session's folders as given and with links resolved. A
// path itself is not resolved, because it may name a link.
func (r *programRun) sessionAreas() [2]projectroot.SessionAreas {
	r.provenance.areasOnce.Do(func() {
		given := projectroot.SessionAreas{Scratch: r.tc.Host.SessionScratchDir, Output: r.tc.Host.SessionOutputDir}
		r.provenance.areas = [2]projectroot.SessionAreas{given, r.tc.SessionAreas()}
	})
	return r.provenance.areas
}

// recordReadPath gives the operation the origin of a file it reads. A walk reads
// many files, so the store is asked for newer records once for all of them, when
// the origins are used.
func (r *programRun) recordReadPath(ctx context.Context, tracker *opProvenanceTracker, file evidence.OriginFile) {
	if r == nil || tracker == nil || !file.Named() {
		return
	}
	ctx = context.WithoutCancel(ctx)
	stored, err := r.loadedCustody(ctx)
	if err != nil {
		tracker.addOrigins(unreadOrigin)
		return
	}
	tracker.addOrigins(r.provenance.origins.of(file, stored))
	tracker.addUnchecked(file, func(files []evidence.OriginFile) evidence.ExternalContent {
		content, err := r.lookupCustody(ctx, files)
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
	r.recordReadPath(ctx, opTrackerFromContext(ctx), r.originFile(path))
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
	_, _, _ = r.captureBeforeCustody(ctx, tracker)
	changes := r.fileChangeObserver(ctx, tracker)
	ctx = withOpTracker(ctx, tracker)
	ctx = evidence.WithExchangeProvenanceObserver(ctx, tracker.addExchange)
	ctx = evidence.WithContentReadObserver(ctx, func(path string) { r.recordReadPath(ctx, tracker, r.originFile(path)) })
	ctx = evidence.WithContentOriginsReader(ctx, tracker.contentOrigins)
	ctx = evidence.WithUnpackFilesObserver(ctx, r.unpackFilesObserver(ctx))
	return evidence.WithFileChangeObserver(ctx, changes)
}

// followRequest gives the operation what the shell put into its words, and
// connects the streams that its operands name.
func (t *opProvenanceTracker) followRequest(request commandprogram.OperationRequest) {
	t.addOrigins(evidence.ExternalContent(request.Origins))
	for _, field := range request.Argv {
		for _, part := range field.Parts() {
			if part.Substitution.IsInput() {
				t.setInputPipe(part.Substitution)
			}
			part.Substitution.WriteOrigins(func() commandprogram.ContentOrigins {
				return commandprogram.ContentOrigins(t.streamOrigins())
			})
		}
	}
}

func (r *programRun) wrapProducerStreams(ctx context.Context, tracker *opProvenanceTracker, outClass, errClass outputStreamClass, streams commandprogram.Streams) (commandprogram.Streams, func()) {
	inPipe := pipeIdentityOf(streams.Input)
	outPipe := pipeIdentityOf(locatedRoot(streams.Output))
	streams.Input = trackOriginInput(streams.Input, tracker)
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
			r.provenance.origins.add(r.originFile(f), content, false)
		}
		for _, dir := range ex.WrittenTrees {
			r.provenance.origins.add(r.originFile(dir), content, true)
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
	readableContent := tracker.readableOrigins()
	if outWrote {
		r.routeExternalStream(outClass, streamContent)
		r.routeReadableStream(outClass, readableContent)
	}
	if errWrote {
		r.routeExternalStream(errClass, streamContent)
		r.routeReadableStream(errClass, readableContent)
	}
	if outWrote || errWrote {
		tracker.mu.Lock()
		inputs := slices.Clone(tracker.inputs)
		tracker.mu.Unlock()
		for _, input := range inputs {
			notifier, ok := input.(interface{ OnOrigins(func(bool, []string)) })
			if !ok {
				continue
			}
			notifier.OnOrigins(func(held bool, urls []string) {
				if !held {
					return
				}
				content := evidence.ExternalContent{Held: true, URLs: urls}
				if outWrote {
					r.routeExternalStream(outClass, content)
				}
				if errWrote {
					r.routeExternalStream(errClass, content)
				}
			})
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

func (r *programRun) routeReadableStream(cls outputStreamClass, content evidence.ExternalContent) {
	if !content.Held {
		return
	}
	switch {
	case cls.topLevel:
		r.markDirectExternalOutput(content.URLs)
	case cls.redirect != nil:
		if cls.redirect.file.InSessionArea() {
			cls.redirect.addOrigin(content)
		}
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
			SessionID: tc.Identity.SessionID, ChatSessionID: tc.ChatSessionID(),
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
