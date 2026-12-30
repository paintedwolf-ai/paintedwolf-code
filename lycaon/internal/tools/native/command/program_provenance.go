package command

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"sort"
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
	ExternalCustodyForPaths(ctx context.Context, sessionID, projectDir string, paths []string) (evidence.ExternalContent, error)
}

type ProgramProvenance interface {
	BeginProgramPublication(ctx context.Context, sessionID, programID string) error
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
	custodyFiles         map[string]evidence.ExternalContent
	custodyTrees         map[string]evidence.ExternalContent
	clearedFiles         map[string]bool
	activeTrackers       []*opProvenanceTracker
	custodyErr           error
	printedPages         []evidence.DeliveredPage
	pipeEdges            map[any]pipeStageDisposition
}

type opProvenanceTracker struct {
	mu        sync.Mutex
	exchanges []evidence.ExchangeProvenance
	readPaths []string
	// networkURLs are destinations a program the op ran has reached;
	// what it read from them may be in anything it wrote.
	networkURLs     []string
	untrustedOutput bool
	// writtenPaths are files the op itself wrote from whatever it read.
	writtenPaths []string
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
	t.mu.Lock()
	t.untrustedOutput = true
	t.mu.Unlock()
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
	roots := r.tc.Source.Roots
	if abs, ref, err := projectroot.ResolveAbs(roots, r.tc.Source.ActiveRootID, display); err == nil && !ref.External {
		return projectroot.Qualify(roots, r.tc.Source.ActiveRootID, ref, abs)
	}
	return filepath.ToSlash(filepath.Clean(path))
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

// observeContentFlow records an owner's read of stored content for the op's
// streams, and carries the custody of what it read to files it derived from it.
func (r *programRun) observeContentFlow(ctx context.Context, tracker *opProvenanceTracker, flow evidence.ContentFlow) {
	if r == nil || tracker == nil {
		return
	}
	if len(flow.Files) > 0 {
		tracker.mu.Lock()
		for _, file := range flow.Files {
			if norm := r.normalizeProvenancePath("", file); norm != "" {
				tracker.writtenPaths = append(tracker.writtenPaths, norm)
			}
		}
		tracker.mu.Unlock()
	}
	source := r.normalizeProvenancePath("", flow.Source)
	if source == "" {
		return
	}
	tracker.addReadPath(source)
	if len(flow.Files) == 0 {
		return
	}
	content, err := r.lookupCustody(context.WithoutCancel(ctx), []string{source})
	if err != nil {
		r.recordCustodyError(err)
		return
	}
	for _, file := range flow.Files {
		r.addCustodyFile(r.normalizeProvenancePath("", file), content)
	}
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
	content, err := r.lookupCustody(context.Background(), []string{normPath})
	if err != nil {
		r.recordCustodyError(err)
		return
	}
	if content.Held {
		r.markPipedExternalOutput(content.URLs)
	}
}

func (r *programRun) beginOpTracker() *opProvenanceTracker {
	t := &opProvenanceTracker{}
	r.provenance.mu.Lock()
	r.provenance.activeTrackers = append(r.provenance.activeTrackers, t)
	r.provenance.mu.Unlock()
	return t
}

func (r *programRun) wrapProducerStreams(ctx context.Context, tracker *opProvenanceTracker, outClass, errClass outputStreamClass, streams commandprogram.Streams) (commandprogram.Streams, func()) {
	inPipe := pipeIdentityOf(streams.Input)
	outPipe := pipeIdentityOf(locatedRoot(streams.Output))
	var outCounter, errCounter *countingStreamWriter
	streams.Output, outCounter = countProducerStream(streams.Output)
	streams.Error, errCounter = countProducerStream(streams.Error)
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
		redirected: outClass.redirectPath != "",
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
	readPaths := append([]string(nil), tracker.readPaths...)
	networkURLs := append([]string(nil), tracker.networkURLs...)
	writtenPaths := append([]string(nil), tracker.writtenPaths...)
	untrustedOutput := tracker.untrustedOutput
	tracker.mu.Unlock()
	if len(networkURLs) > 0 {
		content := evidence.ExternalContentFrom(networkURLs...)
		for _, written := range writtenPaths {
			r.addCustodyFile(written, content)
		}
	}

	opExternal := evidence.ExternalContent{Held: untrustedOutput}
	r.routeExternalStream(outClass, opExternal)
	for _, ex := range exchanges {
		if ex.Page != nil && outClass.topLevel {
			r.provenance.mu.Lock()
			r.provenance.printedPages = append(r.provenance.printedPages, *ex.Page)
			r.provenance.mu.Unlock()
		}
		if !ex.External || len(ex.ObservedURLs) == 0 {
			for _, f := range ex.WrittenFiles {
				r.clearCustodyFile(r.normalizeProvenancePath("", f))
			}
			continue
		}
		content := evidence.ExternalContentFrom(ex.ObservedURLs...)
		opExternal.Add(content)
		for _, f := range ex.WrittenFiles {
			r.addCustodyFile(r.normalizeProvenancePath("", f), content)
		}
		for _, dir := range ex.WrittenTrees {
			r.addCustodyTree(r.normalizeProvenancePath("", dir), content)
		}
		if ex.WroteStdout {
			r.routeExternalStream(outClass, content)
		}
		if ex.WroteStderr {
			r.routeExternalStream(errClass, content)
		}
	}

	// Content read from custody files or by an external process from the
	// network reaches whichever streams the op wrote. The op's reads already
	// happened, so their custody settles even after a stop canceled the op.
	var streams evidence.ExternalContent
	if len(readPaths) > 0 {
		content, err := r.lookupCustody(context.WithoutCancel(ctx), readPaths)
		if err != nil {
			r.recordCustodyError(err)
			return
		}
		streams = content
	}
	streams.Add(evidence.ExternalContentFrom(networkURLs...))
	if streams.Held {
		if outWrote {
			r.routeExternalStream(outClass, streams)
		}
		if errWrote {
			r.routeExternalStream(errClass, streams)
		}
	}

	if outClass.redirectPath != "" && !opExternal.Held && !streams.Held && outWrote {
		if piped := r.pipedExternal(); piped.Held {
			r.addCustodyFile(outClass.redirectPath, piped)
		} else if outClass.redirectOperator == ">" || outClass.redirectOperator == "&>" {
			r.clearCustodyFile(outClass.redirectPath)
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
	case cls.redirectPath != "":
		r.addCustodyFile(cls.redirectPath, content)
	case cls.piped:
		r.markPipedExternalOutput(content.URLs)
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

func (r *programRun) pipedExternal() evidence.ExternalContent {
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	if !r.provenance.pipedExternalOutput {
		return evidence.ExternalContent{}
	}
	return evidence.ExternalContent{Held: true, URLs: slices.Clone(r.provenance.externalURLs)}
}

func (r *programRun) addCustodyFile(normPath string, content evidence.ExternalContent) {
	if normPath == "" || !content.Held {
		return
	}
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	delete(r.provenance.clearedFiles, normPath)
	r.provenance.custodyFiles = addCustody(r.provenance.custodyFiles, normPath, content)
}

// addCustodyTree records a directory the program filled from the network.
func (r *programRun) addCustodyTree(normPath string, content evidence.ExternalContent) {
	if normPath == "" || !content.Held {
		return
	}
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	r.provenance.custodyTrees = addCustody(r.provenance.custodyTrees, normPath, content)
}

func addCustody(held map[string]evidence.ExternalContent, normPath string, content evidence.ExternalContent) map[string]evidence.ExternalContent {
	if held == nil {
		held = map[string]evidence.ExternalContent{}
	}
	entry := held[normPath]
	entry.URLs = slices.Clone(entry.URLs)
	entry.Add(content)
	held[normPath] = entry
	return held
}

// treeCustodyLocked is the custody of the nearest tree this program filled
// that holds normPath. Callers hold r.provenance.mu.
func (r *programRun) treeCustodyLocked(normPath string) evidence.ExternalContent {
	for dir := normPath; dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
		if content := r.provenance.custodyTrees[dir]; content.Held {
			return content
		}
	}
	return evidence.ExternalContent{}
}

func (r *programRun) clearCustodyFile(normPath string) {
	if normPath == "" {
		return
	}
	r.provenance.mu.Lock()
	defer r.provenance.mu.Unlock()
	if r.provenance.custodyFiles != nil {
		delete(r.provenance.custodyFiles, normPath)
	}
	if r.provenance.clearedFiles == nil {
		r.provenance.clearedFiles = make(map[string]bool)
	}
	r.provenance.clearedFiles[normPath] = true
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
	store := r.Provenance
	run.provenance.mu.Lock()
	if err := run.provenance.custodyErr; err != nil {
		run.provenance.mu.Unlock()
		return evidence.ProgramHTTPProvenance{}, err
	}
	ingested := run.provenance.directExternalOutput || (run.provenance.pipedExternalOutput && hasModelVisibleOutput)
	var observedURLs []string
	if ingested {
		observedURLs = appendUniqueProvenanceStrings(observedURLs, run.provenance.externalURLs...)
	}
	var custodyPaths []string
	for path := range run.provenance.custodyFiles {
		custodyPaths = append(custodyPaths, path)
	}
	sort.Strings(custodyPaths)
	for _, path := range custodyPaths {
		observedURLs = appendUniqueProvenanceStrings(observedURLs, run.provenance.custodyFiles[path].URLs...)
	}
	var custodyTrees []string
	for path := range run.provenance.custodyTrees {
		custodyTrees = append(custodyTrees, path)
	}
	sort.Strings(custodyTrees)
	for _, path := range custodyTrees {
		observedURLs = appendUniqueProvenanceStrings(observedURLs, run.provenance.custodyTrees[path].URLs...)
	}
	var clearedCandidates []string
	for p, cleared := range run.provenance.clearedFiles {
		if cleared && p != "" {
			clearedCandidates = append(clearedCandidates, p)
		}
	}
	sort.Strings(clearedCandidates)
	run.provenance.mu.Unlock()

	commitCtx := context.WithoutCancel(ctx)
	projDir := run.projectDir()
	var clearedPaths []string
	for _, path := range clearedCandidates {
		sessions := []string{run.tc.Identity.SessionID}
		if chatID := run.tc.ChatSessionID(); chatID != "" && chatID != run.tc.Identity.SessionID {
			sessions = append(sessions, chatID)
		}
		for _, sessionID := range sessions {
			existing, err := store.ExternalCustodyForPaths(commitCtx, sessionID, projDir, []string{path})
			if err != nil {
				return evidence.ProgramHTTPProvenance{}, err
			}
			if existing.Held {
				clearedPaths = append(clearedPaths, path)
				break
			}
		}
	}

	return evidence.ProgramHTTPProvenance{
		ProgramID:        run.root.Identity.ProgramID,
		UntrustedContent: ingested,
		ObservedURLs:     observedURLs,
		CustodyPaths:     custodyPaths,
		CustodyTrees:     custodyTrees,
		ClearedPaths:     clearedPaths,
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
