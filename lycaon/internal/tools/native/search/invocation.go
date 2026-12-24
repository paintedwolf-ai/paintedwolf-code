package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// invocation is one utility run: its bound argv, streams and pins.
type invocation struct {
	ctx       context.Context
	owners    *Owners
	tc        tools.ToolContext
	paths     *projectpaths.ProgramPaths
	dispatch  commandprogram.Dispatch
	request   commandprogram.OperationRequest
	spec      toolcontract.CommandSpecification
	argv      commandprogram.BoundArgv
	input     io.Reader
	rawInput  io.Reader
	rawOutput io.Writer
	stderr    io.Writer
	out       *output
	// status is the worst ordinary status so far; failure is the status a
	// failure reports (grep and rg use 2, find 1).
	status  int
	failure int
	// noMatchPublishes marks a complete status-one search as publishable.
	noMatchPublishes bool
	effects          toolcontract.EffectCertainty
	releases         []func()
	pins             []toolcontract.ExecutionRevision
	flushedPins      int
	pinReleases      []func()
	fzfPlan          *fzfPreparedPlan
}

func newInvocation(ctx context.Context, p Prepared, tc tools.ToolContext, streams commandprogram.Streams) *invocation {
	if _, ok := tools.ProgramDraftsFrom(ctx); !ok {
		ctx = tools.WithProgramDrafts(ctx, tools.NewProgramDrafts(tc.Invocation.ToolName, nil))
	}
	owners := *p.owners
	if owners.Catalog != nil {
		owners.Revisions.Literals = owners.Catalog.Literals
	}
	inv := &invocation{ctx: ctx, owners: &owners, tc: tc, paths: p.paths, dispatch: p.dispatch, request: p.request, spec: p.spec, argv: p.Argv,
		input: streams.Input, rawInput: streams.Input, rawOutput: streams.Output, stderr: streams.Error, failure: 2, effects: toolcontract.EffectNone, fzfPlan: p.fzfPlan}
	if inv.input == nil {
		inv.input = commandprogram.NullInput()
	}
	if inv.stderr == nil {
		inv.stderr = io.Discard
	}
	inv.out = newOutput(ctx, streams.Output, p.owners.streamBytes())
	inv.out.beforeWrite = inv.flushPins
	if !commandprogram.IsNullInput(inv.input) {
		inv.input = drainingInput{input: inv.input, out: inv.out}
	}
	return inv
}

// word is argv[0] as spelled, for diagnostics ("egrep: ...").
func (inv *invocation) word() string { return inv.request.Argv[0].Value }

func (inv *invocation) flag(key string) bool {
	_, ok := inv.argv.Last(key)
	return ok
}

func (inv *invocation) value(key string) (string, bool) {
	option, ok := inv.argv.Last(key)
	if !ok || len(option.Values) == 0 {
		return "", false
	}
	return option.Values[0].Value, true
}

func (inv *invocation) values(key string) []string {
	var out []string
	for _, option := range inv.argv.Options(key) {
		if len(option.Values) > 0 {
			out = append(out, option.Values[0].Value)
		}
	}
	return out
}

// warn writes one diagnostic line; quiet suppresses it (grep -s).
func (inv *invocation) warn(quiet bool, format string, args ...any) {
	if quiet {
		return
	}
	_ = inv.out.drain()
	_, _ = fmt.Fprintf(inv.stderr, "%s: "+format+"\n", append([]any{inv.word()}, args...)...)
}

// fail records an ordinary failure, reported unless quiet.
func (inv *invocation) fail(quiet bool, format string, args ...any) {
	inv.warn(quiet, format, args...)
	inv.status = max(inv.status, inv.failure)
}

// errUsage ends an invocation that already reported an ordinary usage or
// pattern error on stderr.
var errUsage = errors.New("search usage error")

// usage reports an invalid argument, expression or option value on stderr and
// stops the invocation with its ordinary failure status (2 for grep/rg, 1 for
// find).
func (inv *invocation) usage(word, reason string) error {
	if word == "" || word == inv.word() {
		inv.fail(false, "%s", reason)
	} else {
		inv.fail(false, "%s: %s", word, reason)
	}
	return errUsage
}

func capitalizeFirst(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}

// ordinary classifies an input failure the utility reports on stderr and
// survives. Authority, budget and platform refusals stay typed stops.
func ordinary(err error) (string, bool) {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		switch reject.Code {
		case policycode.ReadPathNotFound:
			return projectpaths.UtilityMessage(syscall.ENOENT), true
		case policycode.ReadIsDirectory:
			return projectpaths.UtilityMessage(syscall.EISDIR), true
		}
		return "", false
	}
	var pathErr *projectpaths.PathError
	if errors.As(err, &pathErr) {
		return "", false
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return projectpaths.UtilityMessage(syscall.ENOENT), true
	case errors.Is(err, fs.ErrPermission):
		return projectpaths.UtilityMessage(syscall.EACCES), true
	}
	return "", false
}

// patternRejection carries a search pattern or budget stop as its public code.
func patternRejection(err error) error {
	var pattern *textsearch.PatternError
	if errors.As(err, &pattern) {
		return errors.Join(err, &toolrejection.ToolReject{Code: pattern.Code, Data: map[string]any{
			"pattern": pattern.Pattern, "offset": pattern.Offset, "detail": pattern.Detail,
		}})
	}
	var budget *textsearch.BudgetError
	if errors.As(err, &budget) {
		data := map[string]any{"limit_id": budget.Resource, "maximum": budget.Maximum, "observed": budget.Observed}
		var stop *grepRecordStop
		if errors.As(err, &stop) {
			maps.Copy(data, stop.facts())
		}
		return errors.Join(err, &toolrejection.ToolReject{Code: policycode.GrepMatchBudget, Data: data})
	}
	return err
}

// capture pins one file operand's exact bytes before any are searched.
func (inv *invocation) capture(bound projectpaths.BoundPath) ([]byte, error) {
	content, _, err := inv.capturePinned(bound)
	return content, err
}

// capturePinned also returns the stream-mapping identity of the capture.
func (inv *invocation) capturePinned(bound projectpaths.BoundPath) ([]byte, *toolcontract.SourcePin, error) {
	captured, err := inv.owners.Revisions.CaptureBytes(inv.ctx, inv.tc, bound.Resolved.Abs, inv.owners.readBytes())
	if err != nil {
		return nil, nil, err
	}
	inv.releases = append(inv.releases, captured.Close)
	if err := inv.recordPin(captured.Revision); err != nil {
		return nil, nil, err
	}
	if pin, ok := captured.Revision.SourcePin(); ok {
		return captured.Bytes, &pin, nil
	}
	return captured.Bytes, nil, nil
}

// openPinnedStream pins one file operand and returns a stream over its bytes.
func (inv *invocation) openPinnedStream(bound projectpaths.BoundPath) (native.ExecutionStream, *toolcontract.SourcePin, error) {
	streamed, err := inv.owners.Revisions.OpenStream(inv.ctx, inv.tc, bound.Resolved.Abs, 0)
	if err != nil {
		return native.ExecutionStream{}, nil, err
	}
	return inv.finishPinnedStream(streamed)
}

func (inv *invocation) openWalkedPinnedStream(e entry, w *walker) (native.ExecutionStream, *toolcontract.SourcePin, error) {
	if e.depth == 0 || e.link || e.followed || w == nil || strings.HasSuffix(strings.ToLower(e.name), ".gz") {
		return inv.openPinnedStream(e.bound)
	}
	var catalog *native.CatalogObservation
	if e.bound.Resolved.External {
		if e.catalog == nil || !e.catalog.Valid() {
			return inv.openPinnedStream(e.bound)
		}
		catalog = &native.CatalogObservation{RootPath: e.catalog.RootPath, Rel: e.catalog.Rel}
	}
	root := w.readRootFor(e)
	streamed, err := inv.owners.Revisions.OpenBoundWalkedStream(inv.ctx, inv.tc, e.bound, root, catalog, 0)
	if err != nil {
		return native.ExecutionStream{}, nil, err
	}
	return inv.finishPinnedStream(streamed)
}

func (inv *invocation) finishPinnedStream(streamed native.ExecutionStream) (native.ExecutionStream, *toolcontract.SourcePin, error) {
	if err := inv.recordPin(streamed.Revision); err != nil {
		_ = streamed.Reader.Close()
		return native.ExecutionStream{}, nil, err
	}
	if pin, ok := streamed.Revision.SourcePin(); ok {
		return streamed, &pin, nil
	}
	return streamed, nil, nil
}

// readAll releases a pattern program from stdin through the shared whole-input owner.
func (inv *invocation) readAll(r io.Reader) ([]byte, error) {
	buffer, err := inv.owners.Revisions.ReadWholeInput(inv.ctx, r, inv.owners.limit("whole_file_bytes"))
	if err != nil {
		return nil, err
	}
	inv.releases = append(inv.releases, buffer.Close)
	return buffer.Bytes, nil
}

// settle projects the run onto the producer contract.
func (inv *invocation) settle(err error) (toolcontract.ProducerResult, error) {
	var pattern *textsearch.PatternError
	if errors.As(err, &pattern) && pattern.Code.String() == policycode.GrepRegexInvalid.String() {
		if inv.spec.Name == "find" {
			inv.fail(false, "failed to compile regular expression '%s': %s", pattern.Pattern, capitalizeFirst(pattern.Detail))
		} else {
			inv.fail(false, "%s", capitalizeFirst(pattern.Detail))
		}
		err = nil
	} else if errors.Is(err, errUsage) {
		err = nil
	}
	if flushErr := inv.flushPins(); flushErr != nil && err == nil {
		err = flushErr
	}
	err = tools.CommandResourceRejection(err)
	err = projectpaths.WithPathRejection(patternRejection(err), inv.request.Invocation.Span)
	if err != nil {
		result := toolcontract.ProducerResult{Status: inv.failure, Terminal: toolcontract.ProducerFailed, EffectCertainty: inv.effects}
		if reject := toolrejection.AsToolReject(err); reject != nil {
			result.Status, result.Terminal, result.StopCode = 2, toolcontract.ProducerRefused, reject.Code
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			result.Status, result.Terminal, result.StopCode = 130, toolcontract.ProducerInterrupted, policycode.Code{}
		}
		if inv.effects != toolcontract.EffectNone {
			result.EffectCertainty = toolcontract.EffectUnknown
		}
		return result, err
	}
	result := toolcontract.ProducerResult{Status: inv.status, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: inv.effects}
	switch {
	case inv.status == 0:
		result.PublicationEligible = true
	case inv.noMatchPublishes && inv.status == 1:
		result.PublicationEligible, result.PublicationBasis = true, toolcontract.NativeComparisonPublication
	}
	return result, nil
}

// output meters stdout against stream_throughput_bytes before each write and, when the
// endpoint retains them, records exact source mappings for bytes copied from
// a pinned capture or a mapped stdin. Prefixes, separators and replacements
// carry none.
type output struct {
	ctx              context.Context
	w                io.Writer
	beforeWrite      func() error
	mappings         commandprogram.SourceMappingRecorder
	pending          *toolcontract.StreamSourceMapping
	maximum, written int64
	// printedLine is the number just printed for the next literal bytes.
	printedLine int64
	buffer      []byte
	// held are mappings of bytes still in buffer; a sink maps only bytes it has.
	held       []toolcontract.StreamSourceMapping
	projection *commandprogram.InputProjection
	failure    error
}

// outputBufferBytes bounds held output. One pipe rendezvous per record would
// otherwise cost a writer and reader wakeup.
const outputBufferBytes = 64 << 10

func newOutput(ctx context.Context, w io.Writer, maximum int64) *output {
	if w == nil {
		w = io.Discard
	}
	o := &output{ctx: ctx, w: w, maximum: maximum}
	o.mappings, _ = w.(commandprogram.SourceMappingRecorder)
	return o
}

// literal writes bytes taken verbatim from a capture at offset and maps them;
// with no pin, offset is in the mapped stdin. Adjacent ranges of one capture
// coalesce into one mapping.
func (o *output) literal(pin *toolcontract.SourcePin, p []byte, offset int64) error {
	if len(p) == 0 {
		return nil
	}
	outStart := o.written
	if _, err := o.Write(p); err != nil {
		return err
	}
	if o.mappings == nil || pin == nil {
		if o.mappings != nil {
			o.projection.Copied(offset, outStart, int64(len(p)))
		}
		o.printedLine = 0
		return nil
	}
	next := toolcontract.StreamSourceMapping{Source: *pin, SourceStartByte: offset, SourceEndByte: offset + int64(len(p)), OutputStartByte: outStart, OutputEndByte: o.written, PrintedLine: o.printedLine}
	o.printedLine = 0
	if last := o.pending; last != nil && next.PrintedLine == 0 && last.Source == next.Source && last.SourceEndByte == next.SourceStartByte && last.OutputEndByte == next.OutputStartByte {
		last.SourceEndByte, last.OutputEndByte = next.SourceEndByte, next.OutputEndByte
		return nil
	}
	if err := o.flush(); err != nil {
		return err
	}
	o.pending = &next
	return nil
}

// flush records the mapping still being extended.
func (o *output) flush() error {
	if o.pending == nil {
		return nil
	}
	pending := *o.pending
	o.pending = nil
	return o.record(pending)
}

// record maps output bytes once the sink has them.
func (o *output) record(m toolcontract.StreamSourceMapping) error {
	if len(o.buffer) > 0 {
		o.held = append(o.held, m)
		return nil
	}
	return o.mappings.RecordSourceMapping(m)
}

// mapStdin carries mapped stdin through the search that run performs.
func (o *output) mapStdin(ctx context.Context, input io.Reader, memory *toolcontract.ProgramMemory, run func() error) error {
	if o.mappings == nil {
		return run()
	}
	o.projection = commandprogram.NewInputProjection(ctx, input, memory)
	defer func() {
		o.projection.Close()
		o.projection = nil
	}()
	err := run()
	if err == nil {
		err = o.drain()
	}
	if err == nil {
		err = o.flush()
	}
	if err == nil {
		err = o.projection.Record(o.mappings)
	}
	return err
}

func (o *output) Write(p []byte) (int, error) {
	if len(p) > 0 && o.beforeWrite != nil {
		if err := o.beforeWrite(); err != nil {
			return 0, err
		}
	}
	if len(p) >= outputBufferBytes {
		if err := o.drain(); err != nil {
			return 0, err
		}
		return nativeutility.WriteChunked(o.ctx, o.w, "stream_throughput_bytes", o.maximum, &o.written, p)
	}
	if err := o.admit(int64(len(p))); err != nil {
		return 0, err
	}
	o.buffer = append(o.buffer, p...)
	o.written += int64(len(p))
	return len(p), nil
}

// admit makes room for size buffered bytes, refusing them past the stream limit.
func (o *output) admit(size int64) error {
	if o.failure != nil {
		return o.failure
	}
	if err := o.ctx.Err(); err != nil {
		return err
	}
	if o.maximum > 0 && size > o.maximum-o.written {
		return tools.CommandLimitExceeded("stream_throughput_bytes", o.maximum, o.written+size)
	}
	if int64(len(o.buffer))+size > outputBufferBytes {
		return o.drain()
	}
	return nil
}

// drain delivers buffered bytes. Their limit was charged when they were written.
func (o *output) drain() error {
	if o.failure != nil || len(o.buffer) == 0 {
		return o.failure
	}
	var sent int64
	_, o.failure = nativeutility.WriteChunked(o.ctx, o.w, "stream_throughput_bytes", 0, &sent, o.buffer)
	o.buffer = o.buffer[:0]
	held := o.held
	o.held = o.held[:0]
	for _, m := range held {
		if o.failure != nil {
			break
		}
		o.failure = o.mappings.RecordSourceMapping(m)
	}
	return o.failure
}

func (o *output) text(parts ...string) error {
	var size int64
	for _, part := range parts {
		size += int64(len(part))
	}
	if o.maximum > 0 && size > o.maximum-o.written {
		return tools.CommandLimitExceeded("stream_throughput_bytes", o.maximum, o.written+size)
	}
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		if _, err := io.WriteString(o, part); err != nil {
			return err
		}
	}
	return nil
}

// WriteString keeps a buffered record's prefix and terminator from allocating.
func (o *output) WriteString(s string) (int, error) {
	if len(s) >= outputBufferBytes {
		return o.Write([]byte(s))
	}
	if len(s) > 0 && o.beforeWrite != nil {
		if err := o.beforeWrite(); err != nil {
			return 0, err
		}
	}
	if err := o.admit(int64(len(s))); err != nil {
		return 0, err
	}
	o.buffer = append(o.buffer, s...)
	o.written += int64(len(s))
	return len(s), nil
}

// drainingInput delivers held output before a read that would wait, so a
// consumer of a live stream sees each result before the next input arrives.
type drainingInput struct {
	input io.Reader
	out   *output
}

// SettledSourceMappings keeps the wrapped stdin's mappings visible.
func (i drainingInput) SettledSourceMappings(ctx context.Context) ([]toolcontract.StreamSourceMapping, error) {
	mapped, ok := i.input.(commandprogram.MappedInput)
	if !ok {
		return nil, nil
	}
	return mapped.SettledSourceMappings(ctx)
}

func (i drainingInput) Read(p []byte) (int, error) {
	if ready, ok := i.input.(interface{ InputReady() bool }); !ok || !ready.InputReady() {
		if err := i.out.drain(); err != nil {
			return 0, err
		}
	}
	return i.input.Read(p)
}
