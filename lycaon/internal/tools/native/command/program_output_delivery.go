package command

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command/messagereads"
	"github.com/lycaon/lycaon/internal/tools/native/command/outputwindow"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	largeContextOutputBudgetBytes  = 64 << 10
	mediumContextOutputBudgetBytes = 32 << 10
	smallContextOutputBudgetBytes  = 12 << 10
)

// CommandOutputBudget returns the total model-boundary output budget in bytes
// for a given model context window in tokens.
func CommandOutputBudget(contextTokens int) int {
	switch {
	case contextTokens > 0 && contextTokens <= 32768:
		return smallContextOutputBudgetBytes
	case contextTokens > 32768 && contextTokens < 128000:
		return mediumContextOutputBudgetBytes
	default:
		return largeContextOutputBudgetBytes
	}
}

func splitStreamBudgets(totalBudget, stdoutBytes, stderrBytes int) (stdoutBudget, stderrBudget int) {
	switch {
	case stdoutBytes > 0 && stderrBytes > 0:
		stdoutBudget = totalBudget / 2
		stderrBudget = totalBudget - stdoutBudget
	case stdoutBytes > 0:
		stdoutBudget = totalBudget
	case stderrBytes > 0:
		stderrBudget = totalBudget
	default:
		stdoutBudget = totalBudget
		stderrBudget = totalBudget
	}
	return stdoutBudget, stderrBudget
}

func (r *ProgramRuntime) outcome(ctx context.Context, run *programRun, outputs *invocation.ProgramOutputRetention, result toolcontract.ProducerResult, stdout, stderr *programStream, scope captureprojection.Scope, facts receiptFacts) (ProgramOutcome, bool, error) {
	programID := run.root.Identity.ProgramID
	files, err := r.retainChangedFiles(ctx, run, outputs, scope)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	staged, err := r.screenProgramOutputs(ctx, run, stdout, stderr, scope, files)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	defer staged.close()
	if err := collectPublishedPythonStreams(ctx, run, staged); err != nil {
		return ProgramOutcome{}, false, err
	}
	target := evidence.ProgramProvenanceTarget{SessionID: run.tc.Identity.SessionID, ChatSessionID: run.tc.ChatSessionID(), ProjectDir: run.projectDir()}
	for i := range staged {
		if err := attachProgramStream(ctx, r.Recorder, r.UnreadMessages, run, outputs, &staged[i]); err != nil {
			return ProgramOutcome{}, false, err
		}
	}
	preProjection, err := invocation.ProjectProgramForPublication(ctx, r.Recorder, run.tc.Identity.SessionID, programID, receiptNonzeroExecutions)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	assembled, err := buildProgramOutcome(programID, preProjection, result, run)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	facts.apply(&assembled)
	assembled.OutputLimit = staged.screeningLimit(assembled.State, preProjection.Program.StatusCode)
	fitted, err := fitReceipt(ctx, run, staged, assembled, files, facts)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	for _, stream := range staged {
		if err := outputs.AttachDeliveryWindow(ctx, programID, stream.window); err != nil {
			return ProgramOutcome{}, false, err
		}
	}
	prov, err := run.programHTTPProvenance(ctx)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	if err := r.Provenance.StageProgramPublication(ctx, target, prov); err != nil {
		return ProgramOutcome{}, false, err
	}
	if err := r.Provenance.CommitProgramPublication(ctx, target.SessionID, programID); err != nil {
		return ProgramOutcome{}, false, err
	}
	damaged, err := r.materializeProgramOutputs(ctx, outputs, target.SessionID, programID, run.tc.Host.SessionOutputDir)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	if damaged != "" {
		_ = r.Provenance.MarkProgramPublicationDamaged(ctx, target.SessionID, programID, damaged)
		return ProgramOutcome{}, false, fmt.Errorf("%w: %s", blobstore.ErrCorruptStream, damaged)
	}
	projection, err := r.Recorder.ProjectProgram(ctx, run.tc.Identity.SessionID, programID, receiptNonzeroExecutions)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	out, err := buildProgramOutcome(programID, projection, result, run)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	messageReads, err := staged.messageReads(ctx, run)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	if run.tc.Effects.Out != nil {
		receipt, activityErr := r.Recorder.ActivitySummary(ctx, run.tc.Identity.SessionID, programID)
		if activityErr != nil {
			receipt = projection.Program
		}
		run.tc.Effects.Out.CommandProgram = &receipt
		run.tc.Effects.Out.Command.Started = projection.StartedChildren > 0
		defer func() {
			run.tc.Effects.Out.CommandProgram.Outputs = append([]api.CommandProgramOutputWindow(nil), out.Outputs...)
			run.tc.Effects.Out.CommandProgram.MessageReads = messageReads
		}()
	}
	facts.apply(&out)
	populateOutcomeStreams(&out, staged)
	settledStdoutRecords := false
	for _, stream := range staged {
		err := r.recordProgramStreamDelivery(ctx, run, stream)
		settledStdoutRecords = settledStdoutRecords || stream.name == "stdout"
		if err != nil {
			if !recordOutputScreenLimit(run.tc, &out, projection.Program.StatusCode, err) {
				return out, projection.HasAdmittedActivity, err
			}
			break
		}
	}
	if !settledStdoutRecords {
		settleRecordProvenance(run, nil, nil)
	}
	out = applyChangedFiles(out, fitted)
	if err := r.Provenance.MarkProgramPublicationMaterialized(ctx, target.SessionID, programID); err != nil {
		return ProgramOutcome{}, false, err
	}
	run.statePrintedPages()
	return out, projection.HasAdmittedActivity, nil
}

func buildProgramOutcome(programID string, projection invocation.ProgramProjection, result toolcontract.ProducerResult, run *programRun) (ProgramOutcome, error) {
	var settledProcesses int
	if run.tc.Effects.Out != nil {
		run.tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
			settledProcesses = o.Facts.Confine.SettledProcesses
		})
	}
	out, err := projectProgramOutcome(programID, projection)
	if err != nil {
		return ProgramOutcome{}, err
	}
	out.Status, out.StopCode = result.Status, result.StopCode.String()
	out.ProgressUpdate, out.SettledProcesses = run.progressOutcome, settledProcesses
	return out, nil
}

// projectProgramOutcome reads the same ledger facts for an immediate
// receipt and one delivered after the program was parked.
func projectProgramOutcome(programID string, projection invocation.ProgramProjection) (ProgramOutcome, error) {
	out := ProgramOutcome{
		ProgramID:                programID,
		DetailRef:                projection.DetailReference,
		State:                    projection.Program.State,
		ExecutedChildren:         projection.ExecutedChildren,
		CompletedEffects:         projection.CompletedEffects,
		UncertainEffects:         projection.UncertainEffects,
		NativeGaps:               projection.NativeGaps,
		OmittedNonzeroExecutions: projection.OmittedNonzero,
	}
	for _, child := range projection.Nonzero {
		observed, err := projectNonzeroExecution(programID, child)
		if err != nil {
			return ProgramOutcome{}, err
		}
		out.NonzeroExecutions = append(out.NonzeroExecutions, observed)
	}
	return out, nil
}

func (r *ProgramRuntime) retainProgramStream(ctx context.Context, run *programRun, stream *programStream, name string, scope captureprojection.Scope, observe func(context.Context, secretmatch.StreamSpan) error) (*tooloutput.StreamSpill, bool, error) {
	raw, _, err := stream.snapshotInput()
	if err != nil {
		return nil, false, err
	}
	return r.retainScreenedOutput(ctx, run, raw, name, stream.limit, scope, observe)
}

// retainScreenedOutput crosses durable screening once and gives its emitted
// bytes directly to the invocation retention owner.
func (r *ProgramRuntime) retainScreenedOutput(ctx context.Context, run *programRun, raw io.Reader, name string, maximum int64, scope captureprojection.Scope, observe func(context.Context, secretmatch.StreamSpan) error) (*tooloutput.StreamSpill, bool, error) {
	type retained struct {
		spill *tooloutput.StreamSpill
		err   error
	}
	done := make(chan retained, 1)
	input, output := io.Pipe()
	go func() {
		spill, err := tooloutput.RetainScreenedStream(ctx, tooloutput.ScreenedReader(input), tooloutput.StreamSpillOptions{
			Store: r.Recorder.ProgramBlobStore(ctx, r.Blobs), ClaimID: run.root.Identity.ProgramID + ":" + name,
			MaximumBytes: maximum, PreviewBytes: 4 << 10, Published: true, Admission: r.sessionResources(scope.SessionID), WorkingMemory: r.sessionResources(scope.SessionID), RetainedState: r.sessionResources(scope.SessionID),
		})
		_ = input.CloseWithError(err)
		done <- retained{spill, err}
	}()
	metadata, screenErr := r.Projector.ScreenStream(ctx, scope, "capture.native", raw, output, captureprojection.StreamOptions{
		Policy:        secretmatch.StreamPolicy{ManagedEchoes: true},
		WorkingMemory: run.memory,
		Observe:       observe,
		Bounds:        secretmatch.StreamBounds{InputBytes: maximum, OutputBytes: maximum, MemoryBytes: secretmatch.StreamMemoryBytes, DetectorWork: secretmatch.StreamDetectorWork},
	})
	_ = output.CloseWithError(screenErr)
	result := <-done
	if result.err != nil {
		return nil, false, result.err
	}
	spill, err := retainOutcome(result.spill, screenErr)
	return spill, metadata.Redacted, err
}

// retainOutcome applies the retained stream's publication eligibility: a spill
// that failed for a non-limit reason holds an incomplete prefix and must never
// be delivered as the stream's output, while a limit-bounded prefix keeps its
// visible limit metadata.
func retainOutcome(spill *tooloutput.StreamSpill, screenErr error) (*tooloutput.StreamSpill, error) {
	if spill == nil {
		return nil, screenErr
	}
	if outputDeliveryLimit(spill.Failure) != nil {
		return spill, nil
	}
	if spill.Failure != nil {
		return nil, errors.Join(spill.Failure, screenErr, spill.Close())
	}
	if screenErr != nil {
		return nil, errors.Join(screenErr, spill.Close())
	}
	return spill, nil
}

type screenedProgramOutput struct {
	stream        *programStream
	spill         *tooloutput.StreamSpill
	name          string
	budget        int
	redacted      bool
	redactions    []secretmatch.StreamSpan
	sample        outputwindow.Sample
	messages      messagereads.Rows
	inline        string
	window        api.CommandProgramOutputWindow
	ranges        []outputwindow.Part
	releaseSample func()

	releaseMessages []func()
}

type screenedProgramOutputs []screenedProgramOutput

// observeRedactions keeps where a stream's screening notices are, so an unread
// message one of them replaced is known. Only stdout carries message rows.
func (o *screenedProgramOutput) observeRedactions(run *programRun) func(context.Context, secretmatch.StreamSpan) error {
	if o.name != "stdout" {
		return nil
	}
	return func(ctx context.Context, span secretmatch.StreamSpan) error {
		release, err := run.memory.Reserve(ctx, 64)
		if err != nil {
			return err
		}
		o.redactions, o.releaseMessages = append(o.redactions, span), append(o.releaseMessages, release)
		return nil
	}
}

// complete reports whether the retained copy holds the whole stream.
func (o *screenedProgramOutput) complete() bool {
	return !o.stream.truncated && o.spill.Complete
}

// unreadMessages finds the messages the stream carries that the session has yet
// to read. Only message delivery projects across redactions.
func (o *screenedProgramOutput) unreadMessages(ctx context.Context, run *programRun, unread messagereads.Unread, mappings []toolcontract.StreamSourceMapping) (messagereads.Rows, error) {
	if unread == nil || o.name != "stdout" {
		return messagereads.Rows{}, nil
	}
	if o.redacted {
		raw, err := o.stream.snapshotMappings(ctx, o.stream.Len())
		if err != nil {
			return messagereads.Rows{}, err
		}
		defer func() { _ = raw.Close() }()
		mappings = raw.Mappings
	}
	return messagereads.Project(mappings, o.redactions).KeepUnread(ctx, run.tc.Identity.SessionID, unread)
}

// deliver cuts the stream to what sample shows of it.
func (o *screenedProgramOutput) deliver(ctx context.Context, run *programRun, sample outputwindow.Sample) error {
	program := run.root.Identity.ProgramID
	readCommand, err := o.messages.ReadCommand(ctx, run.memory, sample.Parts(), CommandOutputBudget(run.tc.Host.ModelContextWindow))
	if err != nil {
		return err
	}
	o.inline, o.window, o.ranges, err = sample.Window(ctx, programRunOutputReach(ctx, run), outputwindow.Stream{
		Name: o.name, Ref: invocation.ProgramOutputReference(program, o.name), Path: "$output/" + program + "." + o.name,
		Complete: o.complete(), ReadCommand: readCommand,
	})
	if err != nil {
		return err
	}
	o.window.Limit = outputDeliveryLimit(o.spill.Failure)
	return nil
}

// messageReads states what the delivered stdout carries of unread messages.
func (outputs screenedProgramOutputs) messageReads(ctx context.Context, run *programRun) (*api.CommandMessageReads, error) {
	for _, output := range outputs {
		if output.name == "stdout" {
			return output.messages.Reads(ctx, run.memory, output.ranges, CommandOutputBudget(run.tc.Host.ModelContextWindow), output.inline)
		}
	}
	return nil, nil
}

func (outputs screenedProgramOutputs) close() {
	for _, output := range outputs {
		if output.releaseSample != nil {
			output.releaseSample()
		}
		for _, release := range output.releaseMessages {
			release()
		}
		_ = output.spill.Close()
	}
}

// screeningLimit is the output limit the receipt states for the first stream
// whose screening stopped at a limit, as delivery recording reports it.
func (outputs screenedProgramOutputs) screeningLimit(state api.CommandProgramState, exit *int) *api.CommandProgramOutputLimit {
	for _, output := range outputs {
		if output.spill == nil {
			continue
		}
		if limit, _ := outputScreenLimit(state, exit, nil, output.spill.Failure); limit != nil {
			return limit
		}
	}
	return nil
}

// screenProgramOutputs screens both streams with inline windows sized from the
// budget the changed files list leaves them.
func (r *ProgramRuntime) screenProgramOutputs(ctx context.Context, run *programRun, stdout, stderr *programStream, scope captureprojection.Scope, files changedFiles) (screenedProgramOutputs, error) {
	present := 0
	for _, stream := range []*programStream{stdout, stderr} {
		if stream.Len() > 0 {
			present++
		}
	}
	streamBudget := CommandOutputBudget(run.tc.Host.ModelContextWindow) - files.share(CommandOutputBudget(run.tc.Host.ModelContextWindow), present)
	stdoutBudget, stderrBudget := splitStreamBudgets(streamBudget, int(stdout.Len()), int(stderr.Len()))
	var outputs screenedProgramOutputs
	for _, output := range []screenedProgramOutput{
		{stream: stdout, name: "stdout", budget: stdoutBudget},
		{stream: stderr, name: "stderr", budget: stderrBudget},
	} {
		if output.stream.Len() == 0 {
			continue
		}
		var observe func(context.Context, secretmatch.StreamSpan) error
		if r.UnreadMessages != nil {
			observe = output.observeRedactions(run)
		}
		spill, redacted, err := r.retainProgramStream(ctx, run, output.stream, output.name, scope, observe)
		if err != nil {
			if spill != nil {
				_ = spill.Close()
			}
			outputs.close()
			return nil, err
		}
		output.spill, output.redacted = spill, redacted
		outputs = append(outputs, output)
	}
	return outputs, nil
}

func programRunOutputReach(ctx context.Context, run *programRun) toolreach.Request {
	if req := toolreach.FromContext(ctx); req.Known() {
		return req
	}
	if run == nil {
		return toolreach.Offered(nil)
	}
	table := run.tc.Turn.TurnPrograms
	if table == nil {
		// A failure reaches none: no answer is no evidence that a program can run.
		table, _ = run.surface.ProgramTable(ctx)
	}
	return toolreach.Freeze(run.tc.Turn.TurnOfferedToolNames, run.tc.Turn.TurnToolPlan).
		WithProgramTable(table).
		WithSchemas(run.tc.Turn.TurnOfferedToolSchemas)
}

func attachProgramStream(ctx context.Context, recorder *invocation.SQLRecorder, unread messagereads.Unread, run *programRun, outputs *invocation.ProgramOutputRetention, output *screenedProgramOutput) error {
	body, err := output.spill.Open(ctx)
	if err != nil {
		return err
	}
	releaseSample, err := run.memory.Reserve(ctx, int64(2*output.budget+64<<10))
	if err != nil {
		_ = body.Close()
		return err
	}
	output.releaseSample = releaseSample
	output.sample, err = outputwindow.Read(body, output.budget)
	if err := errors.Join(err, body.Close()); err != nil {
		return err
	}
	complete := output.complete()
	var mappings []toolcontract.StreamSourceMapping
	if !output.redacted && complete {
		snapshot, err := output.stream.snapshotMappings(ctx, output.spill.Blob.Size)
		if err == nil && snapshot != nil {
			resolved := resolveOutputMappings(ctx, recorder, run, snapshot.Mappings, output.spill.Blob.Size)
			_ = snapshot.Close()
			output.releaseMessages = append(output.releaseMessages, resolved.Close)
			mappings = resolved.Values()
		}
	}
	if output.messages, err = output.unreadMessages(ctx, run, unread, mappings); err != nil {
		return err
	}
	if err := output.deliver(ctx, run, output.sample); err != nil {
		return err
	}
	retained := invocation.RetainedOutput{Stream: output.name, Reference: output.window.Ref, Complete: complete, Redacted: output.redacted, Mappings: mappings}
	_, err = outputs.Attach(ctx, run.root.Identity.ProgramID, retained, output.spill)
	return err
}

func (r *ProgramRuntime) recordProgramStreamDelivery(ctx context.Context, run *programRun, output screenedProgramOutput) error {
	program := run.root.Identity.ProgramID
	session := run.tc.Identity.SessionID
	window := output.window
	resolved, err := r.Recorder.ReadProgramOutputMappings(ctx, session, program, window.Ref, run.memory)
	if err != nil {
		return err
	}
	defer resolved.Close()
	creditedRecords := map[string]bool{}
	for _, part := range output.ranges {
		r.commitStreamSourceDeliveries(ctx, run, program, window.Ref, part.Data, resolved.Mappings, [][2]int64{{part.Start, part.Start + int64(len(part.Data))}}, creditedRecords)
	}
	if window.Stream == "stdout" {
		settleRecordProvenance(run, resolved.Mappings, creditedRecords)
		commitProgramWindows(ctx, r.SourceObserver, run, program, window.Ref, output.ranges)
	}
	if output.spill != nil {
		if limit := captureprojection.ScreeningLimit(output.spill.Failure); limit != nil {
			return limit
		}
	}
	return nil
}

// A stage may feed a pipe or redirection. Only count its references in the
// screened streams the whole program actually delivers, under their final names.
func collectPublishedPythonStreams(ctx context.Context, run *programRun, streams screenedProgramOutputs) error {
	out := run.tc.Effects.Out
	if out == nil {
		return nil
	}
	// Background stages of the same program record facts under the lock.
	var known map[string]struct{}
	out.WithLock(func(out *tools.ToolInvocationOut) {
		for _, obs := range out.Facts.PythonUnresolvedPlaces {
			if len(obs.StreamReferences) > 0 {
				if known == nil {
					known = make(map[string]struct{}, len(obs.StreamReferences))
				}
				maps.Copy(known, obs.StreamReferences)
			}
		}
	})
	if len(known) == 0 {
		return nil
	}
	delivered := guidance.PythonReferencePlaces{ExecutionID: run.root.Identity.ProgramID}
	for _, stream := range streams {
		body, err := stream.spill.Open(ctx)
		if err != nil {
			return err
		}
		count, err := countPublishedReferences(body, known)
		if err := errors.Join(err, body.Close()); err != nil {
			return err
		}
		if count > 0 {
			delivered.Places = append(delivered.Places, pythonruntime.ReferencePlace{Kind: stream.name, Count: count})
		}
	}
	if len(delivered.Places) > 0 {
		out.WithLock(func(out *tools.ToolInvocationOut) {
			out.Facts = out.Facts.WithPythonReferencePlaces(delivered)
		})
	}
	return nil
}

func countPublishedReferences(body io.Reader, known map[string]struct{}) (int, error) {
	// Every host reference has the same ASCII grammar and width.
	width := 0
	for token := range known {
		width = len(token)
		break
	}
	r := bufio.NewReader(body)
	count := 0
	for {
		_, err := r.ReadSlice('{')
		switch {
		case errors.Is(err, io.EOF):
			return count, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err != nil:
			return 0, err
		}
		tail, err := r.Peek(width - 1)
		if errors.Is(err, io.EOF) {
			return count, nil
		}
		if err != nil {
			return 0, err
		}
		if _, ok := known["{"+string(tail)]; ok {
			count++
			if _, err = r.Discard(len(tail)); err != nil {
				return 0, err
			}
		}
	}
}
