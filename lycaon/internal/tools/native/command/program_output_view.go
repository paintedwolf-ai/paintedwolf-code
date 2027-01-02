package command

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type originPipeWriter interface {
	AddOrigins(held bool, urls []string)
}

type originPipeReader interface {
	Origins() (bool, []string)
}

type outputStreamClass struct {
	topLevel bool
	pipe     originPipeWriter
	redirect *trackedStagedOutput
}

// trackedStagedOutput gathers the origin of all that is written into one
// redirect. The file keeps its own until the redirect is published.
type trackedStagedOutput struct {
	commandprogram.StagedOutput
	run       *programRun
	file      evidence.OriginFile
	mu        sync.Mutex
	content   evidence.ExternalContent
	published bool
}

func (o *trackedStagedOutput) addOrigin(content evidence.ExternalContent) {
	if !content.Held {
		return
	}
	o.mu.Lock()
	o.content.Add(content)
	published := o.published
	o.mu.Unlock()
	if published && o.file.Named() {
		o.run.provenance.origins.add(o.file, content, false)
	}
}

func (o *trackedStagedOutput) Publish(ctx context.Context) (commandprogram.OutputPublished, error) {
	if !o.file.Named() {
		return o.StagedOutput.Publish(ctx)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	_, seqs, err := o.run.storedCustody(ctx)
	if err != nil {
		return commandprogram.OutputPublished{}, errors.Join(unreadableOrigins(ctx, err), o.Abandon(context.WithoutCancel(ctx)))
	}
	if o.content.Held {
		if err := o.run.journalOrigins(ctx, []evidence.FileOrigin{{
			File: o.file, External: true, URLs: append([]string{}, o.content.URLs...),
		}}); err != nil {
			return commandprogram.OutputPublished{}, errors.Join(err, o.Abandon(context.WithoutCancel(ctx)))
		}
	}
	published, err := o.StagedOutput.Publish(ctx)
	switch {
	case err != nil && published == commandprogram.OutputPublished{}: // The file keeps its content.
	case published.Appended:
		o.published = true
		o.run.provenance.origins.add(o.file, o.content, false)
	default:
		o.published = true
		o.run.provenance.origins.replaceAt(o.file, o.content, false, seqs)
	}
	return published, err
}

type trackedOutputPublication struct {
	inner commandprogram.OutputPublication
	paths *projectpaths.ProgramPaths
	run   *programRun
}

func (p *trackedOutputPublication) CheckOutput(ctx context.Context, destination commandprogram.OutputDestination) error {
	if err := p.run.checkFile(ctx, p.paths, "redirect", destination.Target.Value, true); err != nil {
		return err
	}
	if checker, ok := p.inner.(commandprogram.OutputPreflight); ok {
		return checker.CheckOutput(ctx, destination)
	}
	return nil
}

func (p *trackedOutputPublication) Open(ctx context.Context, destination commandprogram.OutputDestination) (commandprogram.StagedOutput, error) {
	if err := p.run.checkFile(ctx, p.paths, "redirect", destination.Target.Value, true); err != nil {
		return nil, err
	}
	if len(p.run.requestedWriteRoots) > 0 {
		destination.RequestedWriteRoots = append([]string(nil), p.run.requestedWriteRoots...)
	}
	staged, err := p.inner.Open(ctx, destination)
	if err != nil || staged == nil {
		return staged, err
	}
	rawPath := destination.Target.Value
	if p.paths != nil && rawPath != "" {
		if bound, bindErr := p.paths.Bind(ctx, rawPath, true); bindErr == nil && bound.Null {
			return &trackedStagedOutput{StagedOutput: staged, run: p.run}, nil // Nothing is kept there.
		} else if bindErr == nil && bound.Resolved.DisplayPath != "" {
			rawPath = bound.Resolved.DisplayPath
		}
	}
	return &trackedStagedOutput{
		StagedOutput: staged,
		run:          p.run,
		file:         p.run.originFile(rawPath),
	}, nil
}

type trackedInputRedirection struct {
	inner commandprogram.InputRedirection
	paths *projectpaths.ProgramPaths
	run   *programRun
	use   func(context.Context, commandprogram.InputDestination) toolcontract.ReadUse
}

func (in *trackedInputRedirection) OpenInput(ctx context.Context, destination commandprogram.InputDestination) (io.ReadCloser, error) {
	if err := in.run.checkFile(ctx, in.paths, "redirect", destination.Target.Value, false); err != nil {
		return nil, err
	}
	if in.use != nil {
		destination.Use = in.use(ctx, destination)
	}
	rc, err := in.inner.OpenInput(ctx, destination)
	if err != nil || rc == nil {
		return rc, err
	}
	return &trackedInputReader{ReadCloser: rc, run: in.run, file: in.run.readFile(ctx, in.paths, destination.Target.Value)}, nil
}

// readFile names the file that a path read from the program's folder stands for.
func (r *programRun) readFile(ctx context.Context, paths *projectpaths.ProgramPaths, path string) evidence.OriginFile {
	if paths != nil && path != "" {
		if bound, err := paths.Bind(ctx, path, false); err == nil && bound.Resolved.DisplayPath != "" {
			path = bound.Resolved.DisplayPath
		}
	}
	return r.originFile(path)
}

// trackedInputReader knows where the content came from that it has delivered,
// for every command that reads from the redirect.
type trackedInputReader struct {
	io.ReadCloser
	run       *programRun
	file      evidence.OriginFile
	delivered opProvenanceTracker
}

func (r *trackedInputReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.run.recordReadPath(context.Background(), &r.delivered, r.file)
	}
	return n, err
}

func (r *trackedInputReader) Origins() (bool, []string) {
	content := r.delivered.contentOrigins()
	return content.Held, content.URLs
}

func (p *programPublication) wrapOutput(pub commandprogram.OutputPublication, paths *projectpaths.ProgramPaths) commandprogram.OutputPublication {
	if pub == nil || p == nil || p.run == nil {
		return pub
	}
	return &trackedOutputPublication{inner: pub, paths: paths, run: p.run}
}

func (p *programPublication) wrapInput(in commandprogram.InputRedirection, paths *projectpaths.ProgramPaths, use func(context.Context, commandprogram.InputDestination) toolcontract.ReadUse) commandprogram.InputRedirection {
	if in == nil || p == nil || p.run == nil {
		return in
	}
	return &trackedInputRedirection{inner: in, paths: paths, run: p.run, use: use}
}

// inputUse is what the command behind an input redirect does with it. Without
// one known command it may do anything.
func (d *ProgramDispatcher) inputUse(ctx context.Context, destination commandprogram.InputDestination) toolcontract.ReadUse {
	if len(destination.Reader) == 0 {
		return toolcontract.ReadUseOf(toolcontract.AllCommandEffects())
	}
	use := d.effects.commandsUse(ctx, [][]string{destination.Reader.Values()}, 0)
	return toolcontract.ReadUseOf(use.effects | destination.ReaderStreams)
}

type scopedSource struct {
	source commandprogram.SourceCapture
	paths  *projectpaths.ProgramPaths
	run    *programRun
}

func (s scopedSource) Capture(ctx context.Context, inv toolcontract.OperationInvocation, req commandprogram.SourceCaptureRequest) (commandprogram.CapturedSource, error) {
	if err := s.run.checkFile(ctx, s.paths, "source", req.Path.Value, false); err != nil {
		return commandprogram.CapturedSource{}, err
	}
	captured, err := s.source.Capture(ctx, inv, req)
	if err != nil {
		return captured, err
	}
	origins, err := s.run.lookupCustody(ctx, []evidence.OriginFile{s.run.readFile(ctx, s.paths, req.Path.Value)})
	if err != nil {
		origins = unreadOrigin
	}
	captured.Origins = commandprogram.ContentOrigins(origins)
	return captured, nil
}

// classifyOutputStream finds where an operation's output goes. A writer that
// this does not know belongs to the operation that runs this one, which passes
// its content on.
func classifyOutputStream(w io.Writer, enclosing *opProvenanceTracker) outputStreamClass {
	if shared, ok := w.(interface{ Beneath() io.Writer }); ok {
		return classifyOutputStream(shared.Beneath(), enclosing)
	}
	if w == nil || w == io.Discard {
		return outputStreamClass{}
	}
	if _, ok := locatedRoot(w).(*programStream); ok {
		return outputStreamClass{topLevel: true}
	}
	if staged, ok := w.(*trackedStagedOutput); ok {
		return outputStreamClass{redirect: staged}
	}
	if pw, ok := locatedRoot(w).(originPipeWriter); ok {
		return outputStreamClass{pipe: pw}
	}
	if enclosing != nil {
		return outputStreamClass{pipe: enclosing}
	}
	return outputStreamClass{}
}

func originPipeFromReader(r io.Reader) originPipeReader {
	if r == nil {
		return nil
	}
	if pr, ok := r.(originPipeReader); ok {
		return pr
	}
	return nil
}

// trackOriginInput attaches an input stream's origins to tracker only when the
// command actually reads from it (or hands its OS descriptor to a child).
func trackOriginInput(r io.Reader, tracker *opProvenanceTracker) io.Reader {
	origin := originPipeFromReader(r)
	if origin == nil || tracker == nil {
		return r
	}
	tracked := &originTrackingReader{r: r, origin: origin, tracker: tracker}
	if osIn, ok := r.(commandprogram.OSFileInput); ok {
		return &originTrackingOSFileReader{originTrackingReader: tracked, osIn: osIn}
	}
	return tracked
}

type originTrackingReader struct {
	r       io.Reader
	origin  originPipeReader
	tracker *opProvenanceTracker
	once    sync.Once
}

func (r *originTrackingReader) note() {
	r.once.Do(func() {
		r.tracker.setInputPipe(r.origin)
	})
}

func (r *originTrackingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.note()
	}
	return n, err
}

func (r *originTrackingReader) ReadContext(ctx context.Context, p []byte) (int, error) {
	rc, ok := r.r.(interface {
		ReadContext(context.Context, []byte) (int, error)
	})
	if !ok {
		return r.Read(p)
	}
	n, err := rc.ReadContext(ctx, p)
	if n > 0 {
		r.note()
	}
	return n, err
}

func (r *originTrackingReader) InputReady() bool {
	if ready, ok := r.r.(interface{ InputReady() bool }); ok {
		return ready.InputReady()
	}
	return false
}

func (r *originTrackingReader) SettledSourceMappings(ctx context.Context) ([]toolcontract.StreamSourceMapping, error) {
	mapped, ok := r.r.(commandprogram.MappedInput)
	if !ok {
		return nil, nil
	}
	return mapped.SettledSourceMappings(ctx)
}

func (r *originTrackingReader) PipeIdentity() any {
	if p, ok := r.r.(commandprogram.StreamPipeIdentity); ok {
		return p.PipeIdentity()
	}
	return nil
}

func (r *originTrackingReader) Origins() (bool, []string) {
	return r.origin.Origins()
}

func (r *originTrackingReader) NegotiateTypedConsumer(ctx context.Context, spec commandprogram.TypedPipeConsumerSpec) (*commandprogram.TypedPipeReceiver, bool) {
	cons, ok := r.r.(commandprogram.TypedPipeConsumer)
	if !ok {
		return nil, false
	}
	recv, accepted := cons.NegotiateTypedConsumer(ctx, spec)
	if accepted {
		r.note()
	}
	return recv, accepted
}

type originTrackingOSFileReader struct {
	*originTrackingReader
	osIn commandprogram.OSFileInput
}

func (r *originTrackingOSFileReader) MaterializeOSFile() (*os.File, error) {
	r.note()
	return r.osIn.MaterializeOSFile()
}

// countingStreamWriter records whether a producer wrote to its stream, which
// record:<relation>/<identity> mappings it projected onto that stream, and
// forwards read origins to an output pipe before bytes reach a concurrent
// downstream stage.
type countingStreamWriter struct {
	w              io.Writer
	bytes          atomic.Int64
	pipe           originPipeWriter
	tracker        *opProvenanceTracker
	recordMu       sync.Mutex
	recordMappings map[string]bool
}

func (c *countingStreamWriter) Write(p []byte) (int, error) {
	if len(p) > 0 && c.pipe != nil && c.tracker != nil {
		if content := c.tracker.streamOrigins(); content.Held {
			c.pipe.AddOrigins(content.Held, content.URLs)
		}
	}
	n, err := c.w.Write(p)
	if n > 0 {
		c.bytes.Add(int64(n))
	}
	return n, err
}

func (c *countingStreamWriter) noteRecordMapping(sourceID string) {
	if !strings.HasPrefix(sourceID, "record:") {
		return
	}
	c.recordMu.Lock()
	if c.recordMappings == nil {
		c.recordMappings = map[string]bool{}
	}
	c.recordMappings[sourceID] = true
	c.recordMu.Unlock()
}

func (c *countingStreamWriter) snapshotRecordMappings() map[string]bool {
	c.recordMu.Lock()
	defer c.recordMu.Unlock()
	if len(c.recordMappings) == 0 {
		return nil
	}
	out := make(map[string]bool, len(c.recordMappings))
	for k, v := range c.recordMappings {
		out[k] = v
	}
	return out
}

func pipeIdentityOf(v any) any {
	if p, ok := v.(commandprogram.StreamPipeIdentity); ok {
		return p.PipeIdentity()
	}
	return nil
}

// countingMappedWriter counts a sink that keeps source mappings. Producers
// batch output for any other sink, so only this form records mappings.
type countingMappedWriter struct {
	counter  *countingStreamWriter
	mappings commandprogram.SourceMappingRecorder
}

func (c countingMappedWriter) Write(p []byte) (int, error) {
	return c.counter.Write(p)
}

func (c countingMappedWriter) RecordSourceMapping(mapping toolcontract.StreamSourceMapping) error {
	if mapping.OutputEndByte > mapping.OutputStartByte {
		c.counter.noteRecordMapping(mapping.Source.SourceID)
	}
	return c.mappings.RecordSourceMapping(mapping)
}

// countProducerStream returns the producer's writer over sink and its count.
func (w *countingStreamWriter) NegotiateTypedProducer(ctx context.Context, spec commandprogram.TypedPipeProducerSpec) (*commandprogram.TypedPipeSender, bool) {
	if w == nil || w.w == nil {
		return nil, false
	}
	if prod, ok := w.w.(commandprogram.TypedPipeProducer); ok {
		return prod.NegotiateTypedProducer(ctx, spec)
	}
	return nil, false
}

func (w countingMappedWriter) NegotiateTypedProducer(ctx context.Context, spec commandprogram.TypedPipeProducerSpec) (*commandprogram.TypedPipeSender, bool) {
	return w.counter.NegotiateTypedProducer(ctx, spec)
}

func countProducerStream(sink io.Writer, pipe originPipeWriter, tracker *opProvenanceTracker) (io.Writer, *countingStreamWriter) {
	counter := &countingStreamWriter{w: nonNilWriter(sink), pipe: pipe, tracker: tracker}
	if mappings, ok := counter.w.(commandprogram.SourceMappingRecorder); ok {
		return countingMappedWriter{counter: counter, mappings: mappings}, counter
	}
	return counter, counter
}

type outputWriteSpan struct{ local, global, length int64 }

type childStreamView struct {
	target   commandprogram.LocatedWriter
	ctx      context.Context
	memory   *toolcontract.ProgramMemory
	copy     io.Writer
	mu       sync.Mutex
	size     int64
	spans    []outputWriteSpan
	release  func()
	disabled bool
}

// newChildStreamView gives one child its own mapping coordinates over a shared
// located stream: a top-level program stream or a pipe.
func newChildStreamView(writer io.Writer) *childStreamView {
	if counted, ok := writer.(countingMappedWriter); ok {
		return newChildStreamView(counted.counter.w)
	}
	source, ok := writer.(commandprogram.LocatedWriter)
	if !ok {
		return nil
	}
	ctx, memory := source.MappingAdmission()
	return &childStreamView{target: source, ctx: ctx, memory: memory}
}

// NegotiateTypedProducer forwards private-pipe typed stage negotiation to the
// underlying BytePipe.
func (v *childStreamView) NegotiateTypedProducer(ctx context.Context, spec commandprogram.TypedPipeProducerSpec) (*commandprogram.TypedPipeSender, bool) {
	if v == nil || v.target == nil {
		return nil, false
	}
	if prod, ok := v.target.(commandprogram.TypedPipeProducer); ok {
		return prod.NegotiateTypedProducer(ctx, spec)
	}
	return nil, false
}

// locatedRoot is the stream beneath any child views and counters.
func locatedRoot(writer io.Writer) io.Writer {
	for {
		switch w := writer.(type) {
		case countingMappedWriter:
			writer = w.counter.w
		case *childStreamView:
			writer = w.target
		default:
			return writer
		}
	}
}

func (v *childStreamView) MappingAdmission() (context.Context, *toolcontract.ProgramMemory) {
	return v.ctx, v.memory
}

func (v *childStreamView) Write(p []byte) (int, error) { n, _, err := v.WriteLocated(p); return n, err }

// WriteLocated returns the offset in this view; the target's offset is kept
// to rebase the mappings this child records.
func (v *childStreamView) WriteLocated(p []byte) (int, int64, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	local := v.size
	n, start, err := v.target.WriteLocated(p)
	if n > 0 {
		if !v.disabled && v.memory != nil {
			span := outputWriteSpan{local: local, global: start, length: int64(n)}
			if len(v.spans) > 0 {
				last := &v.spans[len(v.spans)-1]
				if last.local+last.length == span.local && last.global+last.length == span.global {
					last.length += span.length
				} else {
					v.appendSpan(span)
				}
			} else {
				v.appendSpan(span)
			}
		}
		v.size += int64(n)
		if v.copy != nil {
			copied, copyErr := v.copy.Write(p[:n])
			if err == nil {
				err = copyErr
				if copied != n && err == nil {
					err = io.ErrShortWrite
				}
			}
		}
	}
	return n, local, err
}

func (v *childStreamView) RecordSourceMapping(mapping toolcontract.StreamSourceMapping) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.disabled || v.memory == nil {
		return nil
	}
	first := sort.Search(len(v.spans), func(i int) bool { return v.spans[i].local+v.spans[i].length > mapping.OutputStartByte })
	for _, span := range v.spans[first:] {
		if span.local >= mapping.OutputEndByte {
			break
		}
		start, end := max(span.local, mapping.OutputStartByte), min(span.local+span.length, mapping.OutputEndByte)
		if end <= start {
			continue
		}
		projected := mapping
		projected.OutputStartByte = span.global + start - span.local
		projected.OutputEndByte = projected.OutputStartByte + end - start
		projected.SourceStartByte = mapping.SourceStartByte + start - mapping.OutputStartByte
		projected.SourceEndByte = projected.SourceStartByte + end - start
		if err := v.target.RecordSourceMapping(projected); err != nil {
			return err
		}
	}
	return nil
}

func (v *childStreamView) appendSpan(span outputWriteSpan) {
	if len(v.spans) == cap(v.spans) {
		capacity := max(4, cap(v.spans)*2)
		release, err := v.memory.ReserveProgramState(v.ctx, int64(capacity)*32+256)
		if err != nil {
			v.disable()
			return
		}
		spans := make([]outputWriteSpan, len(v.spans), capacity)
		copy(spans, v.spans)
		if v.release != nil {
			v.release()
		}
		v.spans, v.release = spans, release
	}
	v.spans = append(v.spans, span)
}

func (v *childStreamView) disable() {
	if v.release != nil {
		v.release()
		v.release = nil
	}
	v.spans = nil
	v.disabled = true
}
func (v *childStreamView) Close() { v.mu.Lock(); defer v.mu.Unlock(); v.disable() }
