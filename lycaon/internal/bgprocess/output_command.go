package bgprocess

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ReadCommandOutput projects the complete window before selecting raw cursors.
func (r *Output) ReadCommandOutput(ctx context.Context, sessionID, handle string, cursor int64) (OutputSnapshot, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return OutputSnapshot{}, err
	}
	snapshot, err := r.ReadRawOutput(sessionID, handle, 0)
	if err != nil {
		return OutputSnapshot{}, err
	}
	if first := snapshot.Unstarted.First; first != "" {
		// Text that cannot be screened is left out; the count stays.
		if snapshot.Unstarted.First, err = r.ProjectCapturedText(ctx, proc.ProjectID, proc.RootSessionID, proc.SessionID, "unstarted statement", first); err != nil {
			snapshot.Unstarted.First = ""
		}
	}
	proc.publishMu.Lock()
	projection := r.projectWindow(ctx, proc, cursor)
	proc.publishMu.Unlock()
	snapshot.Output.From = cursor
	snapshot.Output.Next = projection.Next
	snapshot.Output.Truncated = projection.Truncated
	snapshot.Output.Chunks = projection.Chunks
	if !projection.Screened && cursor < projection.Next {
		snapshot.Output.Chunks = []OutputChunk{{Cursor: max(cursor, projection.Head), Stream: "combined", Text: captureUnavailableText}}
	}
	return snapshot, nil
}

func (r *Output) screenWindow(ctx context.Context, proc *Process, projector *captureprojection.Projector, raw string) (text string, spans []secretmatch.StreamSpan, longest int64, release func(), err error) {
	memory, err := r.screenMemory()
	if err != nil {
		return "", nil, 0, func() {}, err
	}
	out := projectionText{ctx: ctx, memory: memory, limit: 32 << 20}
	charged := int64(0)
	release = func() { out.data = nil; memory.ReleaseBytes(charged + out.charged) }
	options := captureprojection.StreamOptions{
		WorkingMemory: memory,
		Policy:        secretmatch.StreamPolicy{ManagedEchoes: toolcontract.IsClass(proc.originTool, toolcontract.ClassProgramExecution) || proc.kind == processKindProgram},
		Bounds:        secretmatch.StreamBounds{InputBytes: 32 << 20, OutputBytes: 32 << 20, MemoryBytes: secretmatch.StreamMemoryBytes, DetectorWork: secretmatch.StreamDetectorWork},
		Observe: func(ctx context.Context, span secretmatch.StreamSpan) error {
			if err := memory.ReserveBytes(ctx, 128); err != nil {
				return err
			}
			charged += 128
			spans = append(spans, span)
			return nil
		},
	}
	metadata, screenErr := projector.ScreenStream(ctx, processCaptureScope(proc), "capture.process", strings.NewReader(raw), &out, options)
	if screenErr != nil {
		if screeningLimit(screenErr) == nil {
			return "", nil, metadata.LongestMatch, release, screenErr
		}
		out.data, spans = wholePrefix(out.data, spans)
	}
	if err := memory.ReserveBytes(ctx, int64(len(out.data))); err != nil {
		return "", nil, metadata.LongestMatch, release, err
	}
	charged += int64(len(out.data))
	return string(out.data), spans, metadata.LongestMatch, release, screenErr
}

// screeningLimit returns the limit that ended a screening, or nil when it failed
// for another reason.
func screeningLimit(err error) *captureprojection.LimitError {
	if limit := captureprojection.ScreeningLimit(err); limit != nil {
		return limit
	}
	var memory *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &memory) {
		return &captureprojection.LimitError{Resource: memory.LimitID, Maximum: memory.Maximum, Observed: memory.Observed}
	}
	return nil
}

// wholePrefix cuts what a stopped screening released so that it ends inside no
// replacement and no character, and drops the spans after it.
func wholePrefix(safe []byte, spans []secretmatch.StreamSpan) ([]byte, []secretmatch.StreamSpan) {
	safe = safe[:len(safe)-incompleteRune(string(safe[max(0, len(safe)-utf8.UTFMax):]))]
	for i, span := range spans {
		if span.OutputEnd > int64(len(safe)) {
			return safe[:min(int64(len(safe)), span.OutputStart)], spans[:i]
		}
	}
	return safe, spans
}

// sourceLength is the number of source bytes that screened text stands for.
// Outside the spans both are the same.
func sourceLength(text string, spans []secretmatch.StreamSpan) int {
	if len(spans) == 0 {
		return len(text)
	}
	last := spans[len(spans)-1]
	return int(last.InputEnd) + len(text) - int(last.OutputEnd)
}

// projectedChunks assigns each replacement once while keeping source offsets.
func projectedChunks(chunks []OutputChunk, head, cursor int64, raw, safe string, spans []secretmatch.StreamSpan) []OutputChunk {
	var out []OutputChunk
	index, last := 0, -1
	for _, chunk := range chunks {
		start := max(chunk.Cursor, head, cursor)
		end := min(chunk.Cursor+int64(len(chunk.Text)), head+int64(len(raw)))
		if start >= end {
			continue
		}
		at := start
		var text strings.Builder
		for at < end {
			for index < len(spans) && head+spans[index].InputEnd <= at {
				index++
			}
			if index >= len(spans) || head+spans[index].InputStart >= end {
				text.WriteString(raw[at-head : end-head])
				break
			}
			span := spans[index]
			before := max(at, head+span.InputStart)
			text.WriteString(raw[at-head : before-head])
			if last != index {
				text.WriteString(safe[span.OutputStart:span.OutputEnd])
				last = index
			}
			at = min(end, head+span.InputEnd)
		}
		if text.Len() > 0 {
			out = append(out, OutputChunk{Cursor: start, Stream: chunk.Stream, Text: text.String(), HostOrigin: chunk.HostOrigin, Seq: chunk.Seq})
		}
	}
	return out
}

// projectionText retains screened bytes under the shared publication account.
type projectionText struct {
	ctx     context.Context
	memory  *toolcontract.ProgramMemory
	limit   int64
	data    []byte
	charged int64
}

func (w *projectionText) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	budget := int64(math.MaxInt)
	if w.limit > 0 && w.limit < budget {
		budget = w.limit
	}
	if int64(len(p)) > budget-int64(len(w.data)) {
		return 0, fmt.Errorf("projected output exceeds %d-byte budget", budget)
	}
	needed := len(w.data) + len(p)
	if needed > cap(w.data) {
		doubled := cap(w.data)
		if doubled <= math.MaxInt/2 {
			doubled *= 2
		} else {
			doubled = math.MaxInt
		}
		capacity := max(needed, doubled)
		if int64(capacity) > budget {
			capacity = int(budget)
		}
		if err := w.memory.ReserveBytes(w.ctx, int64(capacity)); err != nil {
			return 0, err
		}
		next := make([]byte, len(w.data), capacity)
		copy(next, w.data)
		w.data = next
		w.memory.ReleaseBytes(w.charged)
		w.charged = int64(capacity)
	}
	w.data = append(w.data, p...)
	return len(p), nil
}
