package bgprocess

import (
	"context"
	"fmt"
	"math"
	"strings"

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
	if projection.Limit != nil && cursor < projection.Next {
		return snapshot, projection.Limit
	}
	if !projection.Screened && cursor < projection.Next {
		snapshot.Output.Chunks = []OutputChunk{{Cursor: max(cursor, projection.Head), Stream: "combined", Text: captureUnavailableText}}
	}
	return snapshot, nil
}

func (r *Output) screenWindow(ctx context.Context, proc *Process, projector *captureprojection.Projector, raw string) (string, []secretmatch.StreamSpan, func(), error) {
	memory, err := r.screenMemory()
	if err != nil {
		return "", nil, func() {}, err
	}
	out := projectionText{ctx: ctx, memory: memory, limit: 32 << 20}
	var spans []secretmatch.StreamSpan
	charged := int64(0)
	release := func() { out.data = nil; memory.ReleaseBytes(charged + out.charged) }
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
	_, err = projector.ScreenStream(ctx, processCaptureScope(proc), "capture.process", strings.NewReader(raw), &out, options)
	if err != nil {
		return "", spans, release, err
	}
	if err := memory.ReserveBytes(ctx, int64(len(out.data))); err != nil {
		return "", spans, release, err
	}
	charged += int64(len(out.data))
	return string(out.data), spans, release, nil
}

// projectedChunks assigns each replacement once while keeping source offsets.
func projectedChunks(chunks []OutputChunk, head, cursor int64, raw, safe string, spans []secretmatch.StreamSpan) []OutputChunk {
	var out []OutputChunk
	index, last := 0, -1
	for _, chunk := range chunks {
		start := max(chunk.Cursor, head, cursor)
		end := chunk.Cursor + int64(len(chunk.Text))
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
