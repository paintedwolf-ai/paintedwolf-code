package command

import (
	"bufio"
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"io"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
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

func (r *ProgramRuntime) outcome(ctx context.Context, run *programRun, outputs *invocation.ProgramOutputRetention, result toolcontract.ProducerResult, stdout, stderr *programStream, scope captureprojection.Scope) (ProgramOutcome, error) {
	programID := run.root.Identity.ProgramID
	staged, err := r.screenProgramOutputs(ctx, run, stdout, stderr, scope)
	if err != nil {
		return ProgramOutcome{}, err
	}
	defer staged.close()
	if err := collectPublishedPythonStreams(ctx, run, staged); err != nil {
		return ProgramOutcome{}, err
	}
	target := evidence.ProgramProvenanceTarget{SessionID: run.tc.Identity.SessionID, ChatSessionID: run.tc.ChatSessionID(), ProjectDir: run.projectDir()}
	for i := range staged {
		if err := attachProgramStream(ctx, r.Recorder, run, outputs, &staged[i]); err != nil {
			return ProgramOutcome{}, err
		}
	}
	if len(staged) > 0 && hasChangedFiles(run.tc) {
		preProjection, err := invocation.ProjectProgramForPublication(ctx, r.Recorder, run.tc.Identity.SessionID, run.root.Identity.ProgramID, 4)
		if err != nil {
			return ProgramOutcome{}, err
		}
		preOut, err := buildProgramOutcome(programID, preProjection, result, run)
		if err != nil {
			return ProgramOutcome{}, err
		}
		populateOutcomeStreams(&preOut, staged)
		if err := fitStagedStreamsToReceiptBudget(ctx, run, staged, &preOut); err != nil {
			return ProgramOutcome{}, err
		}
	}
	for _, stream := range staged {
		if err := outputs.AttachDeliveryWindow(ctx, programID, stream.window); err != nil {
			return ProgramOutcome{}, err
		}
	}
	prov, err := r.programHTTPProvenance(ctx, run, staged.hasVisibleOutput())
	if err != nil {
		return ProgramOutcome{}, err
	}
	if err := r.Provenance.StageProgramPublication(ctx, target, prov); err != nil {
		return ProgramOutcome{}, err
	}
	if err := r.Provenance.CommitProgramPublication(ctx, target.SessionID, programID); err != nil {
		return ProgramOutcome{}, err
	}
	if err := r.materializeProgramOutputs(ctx, outputs, target.SessionID, programID, run.tc.Host.SessionOutputDir); err != nil {
		return ProgramOutcome{}, err
	}
	projection, err := r.Recorder.ProjectProgram(ctx, run.tc.Identity.SessionID, run.root.Identity.ProgramID, 4)
	if err != nil {
		return ProgramOutcome{}, err
	}
	out, err := buildProgramOutcome(programID, projection, result, run)
	if err != nil {
		return ProgramOutcome{}, err
	}
	if run.tc.Effects.Out != nil {
		receipt, activityErr := r.Recorder.ActivitySummary(ctx, run.tc.Identity.SessionID, run.root.Identity.ProgramID)
		if activityErr != nil {
			receipt = projection.Program
		}
		run.tc.Effects.Out.CommandProgram = &receipt
		run.tc.Effects.Out.CommandStarted = projection.StartedChildren > 0
		defer func() {
			run.tc.Effects.Out.CommandProgram.Outputs = append([]api.CommandProgramOutputWindow(nil), out.Outputs...)
		}()
	}
	populateOutcomeStreams(&out, staged)
	for _, stream := range staged {
		err := r.recordProgramStreamDelivery(ctx, run, stream)
		if err != nil {
			if !recordOutputScreenLimit(run.tc, &out, projection.Program.StatusCode, err) {
				return out, err
			}
			break
		}
	}
	out, err = applyChangedFiles(ctx, run, out)
	if err != nil {
		return ProgramOutcome{}, err
	}
	if err := r.Provenance.MarkProgramPublicationMaterialized(ctx, target.SessionID, programID); err != nil {
		return ProgramOutcome{}, err
	}
	run.statePrintedPages()
	return out, nil
}

func buildProgramOutcome(programID string, projection invocation.ProgramProjection, result toolcontract.ProducerResult, run *programRun) (ProgramOutcome, error) {
	var settledProcesses int
	if run.tc.Effects.Out != nil {
		run.tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
			settledProcesses = o.Facts.Confine.SettledProcesses
		})
	}
	out := ProgramOutcome{
		ProgramID:                programID,
		hasAdmittedActivity:      projection.HasAdmittedActivity,
		DetailRef:                projection.DetailReference,
		State:                    projection.Program.State,
		Status:                   result.Status,
		StopCode:                 result.StopCode,
		ExecutedChildren:         projection.ExecutedChildren,
		CompletedEffects:         projection.CompletedEffects,
		UncertainEffects:         projection.UncertainEffects,
		NativeGaps:               projection.NativeGaps,
		OmittedNonzeroExecutions: projection.OmittedNonzero,
		ProgressUpdate:           run.progressOutcome,
		SettledProcesses:         settledProcesses,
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

// retainProgramStream crosses durable screening once and gives its emitted
// stream directly to the invocation retention owner.
func (r *ProgramRuntime) retainProgramStream(ctx context.Context, run *programRun, stream *programStream, name string, scope captureprojection.Scope) (*tooloutput.StreamSpill, bool, error) {
	type retained struct {
		spill *tooloutput.StreamSpill
		err   error
	}
	done := make(chan retained, 1)
	raw, _, err := stream.snapshotInput()
	if err != nil {
		return nil, false, err
	}
	input, output := io.Pipe()
	maximum := stream.limit
	go func() {
		spill, err := tooloutput.RetainScreenedStream(ctx, tooloutput.ScreenedReader(input), tooloutput.StreamSpillOptions{
			Store: r.Recorder.ProgramBlobStore(ctx, r.Blobs), ClaimID: run.root.Identity.ProgramID + ":" + name,
			MaximumBytes: maximum, PreviewBytes: 4 << 10, Admission: r.sessionResources(scope.SessionID), WorkingMemory: r.sessionResources(scope.SessionID), RetainedState: r.sessionResources(scope.SessionID),
		})
		_ = input.CloseWithError(err)
		done <- retained{spill, err}
	}()
	metadata, screenErr := r.Projector.ScreenStream(ctx, scope, "capture.native", raw, output, captureprojection.StreamOptions{
		Policy:        secretmatch.StreamPolicy{ManagedEchoes: true},
		WorkingMemory: run.memory,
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
		return nil, errors.Join(spill.Failure, screenErr)
	}
	return spill, screenErr
}

type screenedProgramOutput struct {
	stream        *programStream
	spill         *tooloutput.StreamSpill
	name          string
	budget        int
	redacted      bool
	sample        outputSample
	inline        string
	window        api.CommandProgramOutputWindow
	ranges        []deliveredOutputPart
	releaseSample func()
}

type screenedProgramOutputs []screenedProgramOutput

func (outputs screenedProgramOutputs) close() {
	for _, output := range outputs {
		if output.releaseSample != nil {
			output.releaseSample()
		}
		_ = output.spill.Close()
	}
}

func (outputs screenedProgramOutputs) hasVisibleOutput() bool {
	for _, output := range outputs {
		if output.inline != "" {
			return true
		}
	}
	return false
}

func (r *ProgramRuntime) screenProgramOutputs(ctx context.Context, run *programRun, stdout, stderr *programStream, scope captureprojection.Scope) (screenedProgramOutputs, error) {
	streamBudget := CommandOutputBudget(run.tc.Host.ModelContextWindow)
	if hasChangedFiles(run.tc) && streamBudget > 2*minChangedFilesReceiptReserve {
		streamBudget -= minChangedFilesReceiptReserve
	}
	stdoutBudget, stderrBudget := splitStreamBudgets(streamBudget, int(stdout.Len()), int(stderr.Len()))
	var outputs screenedProgramOutputs
	for _, output := range []screenedProgramOutput{
		{stream: stdout, name: "stdout", budget: stdoutBudget},
		{stream: stderr, name: "stderr", budget: stderrBudget},
	} {
		if output.stream.Len() == 0 {
			continue
		}
		spill, redacted, err := r.retainProgramStream(ctx, run, output.stream, output.name, scope)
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

func attachProgramStream(ctx context.Context, recorder *invocation.SQLRecorder, run *programRun, outputs *invocation.ProgramOutputRetention, output *screenedProgramOutput) error {
	stream, spill, name, redacted := output.stream, output.spill, output.name, output.redacted
	program := run.root.Identity.ProgramID
	reference := invocation.ProgramOutputReference(program, name)
	outputPath := "$output/" + program + "." + name
	body, err := spill.Open(ctx)
	if err != nil {
		return err
	}
	releaseSample, err := run.memory.Reserve(ctx, int64(2*output.budget+64<<10))
	if err != nil {
		_ = body.Close()
		return err
	}
	output.releaseSample = releaseSample
	sample, err := sampleOutput(body, output.budget)
	if err := errors.Join(err, body.Close()); err != nil {
		return err
	}
	complete := !stream.truncated && spill.Complete
	output.sample = sample
	output.inline, output.window, output.ranges, err = sample.window(ctx, programRunOutputReach(ctx, run), name, reference, outputPath, complete)
	if err != nil {
		return err
	}
	output.window.Limit = outputDeliveryLimit(spill.Failure)
	var mappings []toolcontract.StreamSourceMapping
	if !redacted && complete {
		snapshot, err := stream.snapshotMappings(ctx, spill.Blob.Size)
		if err == nil && snapshot != nil {
			resolved := resolveOutputMappings(ctx, recorder, run, snapshot.Mappings, spill.Blob.Size)
			_ = snapshot.Close()
			defer resolved.Close()
			mappings = resolved.values
		}
	}
	retained := invocation.RetainedOutput{Stream: name, Reference: reference, Complete: complete, Redacted: redacted, Mappings: mappings}
	_, err = outputs.Attach(ctx, program, retained, spill)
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
	for _, part := range output.ranges {
		r.commitStreamSourceDeliveries(ctx, run, program, window.Ref, part.data, resolved.Mappings, [][2]int64{{part.start, part.start + int64(len(part.data))}})
	}
	if window.Stream == "stdout" {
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

const minChangedFilesReceiptReserve = 2 << 10

func hasChangedFiles(tc tools.ToolContext) bool {
	if tc.Effects.Out == nil {
		return false
	}
	var has bool
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		has = len(o.ChangedFiles.Paths) > 0 || o.ChangedFiles.Omitted > 0 || o.ChangedFiles.Incomplete
	})
	return has
}

func snapshotChangedFiles(tc tools.ToolContext) (effects []string, preOmitted int, incomplete bool) {
	if tc.Effects.Out == nil {
		return nil, 0, false
	}
	var raw []string
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		raw = append([]string(nil), o.ChangedFiles.Paths...)
		preOmitted = o.ChangedFiles.Omitted
		incomplete = o.ChangedFiles.Incomplete
	})
	if len(raw) == 0 {
		return nil, preOmitted, incomplete
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, absPath := range raw {
		display := commandDirDisplay(tc, absPath)
		if display == "" {
			continue
		}
		if _, dup := seen[display]; dup {
			continue
		}
		seen[display] = struct{}{}
		out = append(out, display)
	}
	return out, preOmitted, incomplete
}

// fitChangedFiles keeps the longest prefix of effects in effect order whose
// actual serialized JSON receipt bytes (including JSON escaping and overflow
// metadata when truncated) fit within budget. preOmitted carries any overflow
// already spilled past tools.MaxChangedFiles. When even a zero-prefix overflow
// receipt exceeds budget, it degrades overflow fields so the serialized outcome
// still respects budget whenever base itself fits.
func fitChangedFiles(base ProgramOutcome, effects []string, preOmitted, budget int, effectsPath string) (ProgramOutcome, error) {
	if len(effects) == 0 && preOmitted == 0 {
		return base, nil
	}
	if preOmitted == 0 {
		full := base
		full.ChangedFiles = effects
		encoded, err := literaljson.Marshal(full)
		if err != nil {
			return ProgramOutcome{}, err
		}
		if len(encoded) <= budget {
			return full, nil
		}
	}

	candidate := func(prefixLen int) ProgramOutcome {
		c := base
		if prefixLen > 0 {
			c.ChangedFiles = effects[:prefixLen]
		}
		c.OmittedChangedFiles = preOmitted + (len(effects) - prefixLen)
		c.ChangedFilesPath = effectsPath
		c.ChangedFilesTruncated = true
		return c
	}

	zero := candidate(0)
	zeroBytes, err := literaljson.Marshal(zero)
	if err != nil {
		return ProgramOutcome{}, err
	}
	if len(zeroBytes) > budget {
		totalOmitted := preOmitted + len(effects)
		for _, fallback := range []ProgramOutcome{
			func() ProgramOutcome {
				c := base
				c.OmittedChangedFiles = totalOmitted
				c.ChangedFilesTruncated = true
				return c
			}(),
			func() ProgramOutcome {
				c := base
				c.ChangedFilesTruncated = true
				return c
			}(),
		} {
			b, err := literaljson.Marshal(fallback)
			if err != nil {
				return ProgramOutcome{}, err
			}
			if len(b) <= budget {
				return fallback, nil
			}
		}
		return base, nil
	}

	maxPrefix := len(effects) - 1
	if preOmitted > 0 {
		maxPrefix = len(effects)
	}
	if maxPrefix < 0 {
		maxPrefix = 0
	}
	lo, hi := 0, maxPrefix
	best := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		c := candidate(mid)
		b, err := literaljson.Marshal(c)
		if err != nil {
			return ProgramOutcome{}, err
		}
		if len(b) <= budget {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return candidate(best), nil
}

func populateOutcomeStreams(out *ProgramOutcome, staged screenedProgramOutputs) {
	out.Outputs = nil
	out.Truncated = false
	out.Stdout, out.StdoutRef = "", ""
	out.Stderr, out.StderrRef = "", ""
	for _, stream := range staged {
		window := stream.window
		if window.OutputPath != "" {
			out.Outputs = append(out.Outputs, window)
			out.Truncated = out.Truncated || window.Truncated
		}
		if stream.name == "stdout" {
			out.Stdout, out.StdoutRef = stream.inline, window.Ref
		} else {
			out.Stderr, out.StderrRef = stream.inline, window.Ref
		}
	}
}

// reWindowProgramStream derives a tighter window directly from the already
// retained output.sample without rereading the spill, clamping budget >= 1 so
// InlineBudgetBytes always satisfies delivery window validation.
func reWindowProgramStream(ctx context.Context, run *programRun, output *screenedProgramOutput, budget int) error {
	if budget < 1 {
		budget = 1
	}
	program := run.root.Identity.ProgramID
	reference := invocation.ProgramOutputReference(program, output.name)
	outputPath := "$output/" + program + "." + output.name
	complete := !output.stream.truncated && output.spill.Complete
	sub := output.sample.shrink(budget)
	inline, window, ranges, err := sub.window(ctx, programRunOutputReach(ctx, run), output.name, reference, outputPath, complete)
	if err != nil {
		return err
	}
	window.Limit = outputDeliveryLimit(output.spill.Failure)
	output.budget = budget
	output.inline = inline
	output.window = window
	output.ranges = ranges
	return nil
}

// fitStagedStreamsToReceiptBudget shrinks and re-windows inline stdout/stderr
// streams in memory whenever JSON escaping or metadata pushes the serialized
// receipt (including overflow pointer metadata when changed files are present)
// over CommandOutputBudget, keeping Outputs windows and retained ranges accurate
// and preserving InlineBudgetBytes >= 1 for single AttachDeliveryWindow persistence.
func fitStagedStreamsToReceiptBudget(
	ctx context.Context,
	run *programRun,
	staged screenedProgramOutputs,
	out *ProgramOutcome,
) error {
	if len(staged) == 0 || !hasChangedFiles(run.tc) {
		return nil
	}
	totalBudget := CommandOutputBudget(run.tc.Host.ModelContextWindow)
	effects, preOmitted, incomplete := snapshotChangedFiles(run.tc)
	programID := run.root.Identity.ProgramID
	effectsPath := ""
	if !incomplete && strings.TrimSpace(run.tc.Host.SessionOutputDir) != "" {
		effectsPath = "$output/" + programID + ".effects"
	}

	probeFits := func(base ProgramOutcome) (bool, error) {
		probe := base
		probe.OmittedChangedFiles = max(1, len(effects)+preOmitted)
		probe.ChangedFilesPath = effectsPath
		probe.ChangedFilesTruncated = true
		encoded, err := literaljson.Marshal(probe)
		if err != nil {
			return false, err
		}
		return len(encoded) <= totalBudget, nil
	}

	if fits, err := probeFits(*out); err != nil || fits {
		return err
	}

	var stdoutTotal, stderrTotal int
	currentBudget := 0
	for _, s := range staged {
		currentBudget += s.budget
		if s.name == "stdout" {
			stdoutTotal = int(s.window.TotalBytes)
		} else {
			stderrTotal = int(s.window.TotalBytes)
		}
	}

	applyStreamBudget := func(budget int) error {
		outB, errB := splitStreamBudgets(budget, stdoutTotal, stderrTotal)
		for i := range staged {
			b := errB
			if staged[i].name == "stdout" {
				b = outB
			}
			if b < 1 {
				b = 1
			}
			if err := reWindowProgramStream(ctx, run, &staged[i], b); err != nil {
				return err
			}
		}
		populateOutcomeStreams(out, staged)
		return nil
	}

	minBudget := len(staged)
	lo, hi := minBudget, max(minBudget, currentBudget)
	best := minBudget
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if err := applyStreamBudget(mid); err != nil {
			return err
		}
		fits, err := probeFits(*out)
		if err != nil {
			return err
		}
		if fits {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return applyStreamBudget(best)
}

func applyChangedFiles(ctx context.Context, run *programRun, out ProgramOutcome) (ProgramOutcome, error) {
	if run.tc.Effects.Out != nil {
		defer func() { _ = run.tc.Effects.Out.CloseChangedFilesSpool() }()
	}
	effects, preOmitted, incomplete := snapshotChangedFiles(run.tc)
	if len(effects) == 0 && preOmitted == 0 && !incomplete {
		return out, nil
	}
	programID := run.root.Identity.ProgramID
	budget := CommandOutputBudget(run.tc.Host.ModelContextWindow)
	effectsPath := ""
	if !incomplete && strings.TrimSpace(run.tc.Host.SessionOutputDir) != "" {
		effectsPath = "$output/" + programID + ".effects"
	}

	fitted, err := fitChangedFiles(out, effects, preOmitted, budget, effectsPath)
	if err != nil {
		return ProgramOutcome{}, err
	}
	overflowed := incomplete || preOmitted > 0 || fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles > 0 || len(fitted.ChangedFiles) < len(effects)
	if !overflowed {
		return fitted, nil
	}

	if run.tc.Effects.Out != nil {
		run.tc.Effects.Out.TruncateSourceContext()
	}
	if incomplete {
		fitted.ChangedFilesTruncated = true
		fitted.ChangedFilesPath = ""
		return fitted, nil
	}
	if fitted.ChangedFilesPath != "" {
		totalUnique, pubErr := publishChangedFilesOverflowWithChunkCap(ctx, run.tc, programID, effects, preOmitted > 0, defaultSpillDedupChunkCap)
		if pubErr != nil {
			// Never advertise an incomplete overflow page as complete; preserve
			// committed effects and truncation without failing the command.
			fallback, fitErr := fitChangedFiles(out, effects, preOmitted, budget, "")
			if fitErr != nil {
				return ProgramOutcome{}, fitErr
			}
			fallback.ChangedFilesTruncated = true
			fallback.ChangedFilesPath = ""
			return fallback, nil
		}
		if exactPreOmitted := totalUnique - len(effects); exactPreOmitted != preOmitted {
			fitted, err = fitChangedFiles(out, effects, exactPreOmitted, budget, effectsPath)
			if err != nil {
				return ProgramOutcome{}, err
			}
		}
	}
	return fitted, nil
}
