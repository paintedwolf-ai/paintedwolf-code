package bgprocess

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

// captureUnavailableText stands in for output that could not be screened.
const captureUnavailableText = "[Capture screening unavailable]"

// safeProjection is one screened view of a process's retained output window.
type safeProjection struct {
	Text   string
	Chunks []OutputChunk
	// Head is the cursor of the first byte the projection covers. It sits past
	// the buffer head when a withheld range straddled it.
	Head      int64
	Next      int64
	Truncated bool
	// Screened is false when the window could not be projected at all.
	Screened bool
	// Empty is true when the buffer holds nothing to project.
	Empty bool
	// UncertainSuffixBytes is the trailing byte count that cannot yet be
	// certified safe on a live stream.
	UncertainSuffixBytes int
	// Mappings preserves the exact raw-input to rendered-output span mapping
	// produced by screening so visible coverage maps accurately into raw cursors.
	Mappings []secretmatch.StreamSpan
	Limit    *captureprojection.LimitError
}

// projectWindow screens retained bytes together and drops masked tails.
//
// Callers hold proc.publishMu.
func (r *Output) projectWindow(ctx context.Context, proc *Process, cursor int64) safeProjection {
	window := proc.captureWindowLocked()
	projection, withheld := r.screenCaptured(ctx, proc, window, cursor, false)
	proc.withheld = recordWithheld(proc.withheld, window.head, window.start, withheld)
	return projection
}

// capturedWindow is the retained output at one moment. It stays readable
// while writers go on.
type capturedWindow struct {
	chunks    []OutputChunk
	head      int64
	start     int64 // first byte past a withheld range that straddles head
	next      int64
	truncated bool
}

// captureWindowLocked needs proc.publishMu.
func (proc *Process) captureWindowLocked() capturedWindow {
	chunks, next, truncated := proc.buffer.ReadSince(0)
	window := capturedWindow{chunks: chunks, next: next, truncated: truncated}
	if len(chunks) > 0 {
		window.head = chunks[0].Cursor
		window.start = min(withheldThrough(proc.withheld, window.head), next)
	}
	return window
}

// screenCaptured screens the window together and returns the spans it masked.
func (r *Output) screenCaptured(ctx context.Context, proc *Process, window capturedWindow, cursor int64, trackUncertain bool) (safeProjection, []captureprojection.Span) {
	chunks := window.chunks
	if len(chunks) == 0 {
		return safeProjection{Next: window.next, Truncated: window.truncated, Screened: true, Empty: true}, nil
	}
	r.jobs.mu.Lock()
	projector := r.projector
	r.jobs.mu.Unlock()
	out := safeProjection{Head: window.start, Next: window.next, Truncated: window.truncated}
	if projector == nil {
		return out, nil
	}
	memory, err := r.screenMemory()
	if err != nil {
		return out, nil
	}
	rawBytes := int64(0)
	for _, chunk := range chunks {
		rawBytes += int64(len(chunk.Text))
	}
	rawCharge := rawBytes*2 + 1024
	if err = memory.ReserveBytes(ctx, rawCharge); err != nil {
		return out, nil
	}
	defer memory.ReleaseBytes(rawCharge)
	raw := joinOutputChunks(chunks)
	raw = raw[min(int(window.start-window.head), len(raw)):]
	text, mappings, uncertainSuffix, release, err := r.screenWindow(ctx, proc, projector, raw, trackUncertain)
	defer release()
	if err != nil {
		out.Limit = captureprojection.ScreeningLimit(err)
		return out, nil
	}
	copyCharge := int64(len(text))*2 + int64(len(chunks))*128
	if err = memory.ReserveBytes(ctx, copyCharge); err != nil {
		return out, nil
	}
	defer memory.ReleaseBytes(copyCharge)
	spans := make([]captureprojection.Span, len(mappings))
	for i, span := range mappings {
		spans[i] = captureprojection.Span{Start: int(span.InputStart), End: int(span.InputEnd)}
	}
	out.Text = text
	out.Chunks = projectedChunks(chunks, out.Head, cursor, raw, text, mappings)
	out.UncertainSuffixBytes = uncertainSuffix
	out.Mappings = mappings
	out.Screened = true
	return out, spans
}

// withheldThrough returns the end of the range the head sits inside, if any.
func withheldThrough(ranges []cursorRange, head int64) int64 {
	resume := head
	for _, span := range ranges {
		if span.start < head && head < span.end && span.end > resume {
			resume = span.end
		}
	}
	return resume
}

// recordWithheld merges masked spans and prunes from the buffer head.
func recordWithheld(
	ranges []cursorRange, windowHead, spanBase int64, spans []captureprojection.Span,
) []cursorRange {
	out := ranges[:0]
	for _, span := range ranges {
		if span.end > windowHead {
			out = append(out, span)
		}
	}
	for _, span := range spans {
		out = append(out, cursorRange{start: spanBase + int64(span.Start), end: spanBase + int64(span.End)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].start < out[j].start })
	merged := out[:0]
	for _, span := range out {
		if len(merged) > 0 && span.start <= merged[len(merged)-1].end {
			merged[len(merged)-1].end = max(merged[len(merged)-1].end, span.end)
		} else {
			merged = append(merged, span)
		}
	}
	return merged
}

func (r *Output) publishStream(ctx context.Context, proc *Process, stream string, cursor int64) {
	if r == nil || proc == nil {
		return
	}
	r.jobs.mu.Lock()
	silent := proc.silent
	running := proc.running
	r.jobs.mu.Unlock()
	if !silent && running {
		r.sweeper.onOutputChunk() //nolint:contextcheck // The sweeper loop outlives this call and holds its own context.
	}
	if !silent {
		r.notifyWatchOutput(ctx, proc.SessionID, proc.Handle)
		r.scheduleLiveOutput(ctx, proc, false)
	}
	if r.publish == nil || silent {
		// Screen before eviction to retain masked ranges that cross writes
		// even when no SSE stream subscriber is attached.
		if proc.buffer.Overflowing() {
			proc.publishMu.Lock()
			r.projectWindow(ctx, proc, 0)
			proc.publishMu.Unlock()
		}
		return
	}
	proc.publishMu.Lock()
	projection := r.projectWindow(ctx, proc, 0)
	if projection.Empty {
		proc.publishMu.Unlock()
		return
	}
	text := projection.Text
	if !projection.Screened {
		text = captureUnavailableText
	}
	reset := !strings.HasPrefix(text, proc.safePublished)
	if !reset {
		text = strings.TrimPrefix(text, proc.safePublished)
		proc.safePublished += text
	} else {
		proc.safePublished = text
	}
	next, truncated := projection.Next, projection.Truncated
	proc.publishMu.Unlock()
	if text == "" {
		return
	}
	r.publish(ctx, proc.ProjectID, proc.SessionID, api.BackgroundProcessEvent{
		ProcessID: proc.Handle,
		SessionID: proc.SessionID,
		Stream:    stream,
		Text:      text,
		EndOffset: next,
		Running:   running,
		Truncated: truncated,
		Reset:     reset,
	})
}

// tailScreening records whether projection produced a safe tail.
type tailScreening int

const (
	// tailScreened means the projection completed.
	tailScreened tailScreening = iota
	// tailFailed suppresses a tail whose projection failed.
	tailFailed
)

// safeOutput screens the whole retained window; callers cut their own tail
// from it so the tail and the body are one screening.
func (r *Output) safeOutput(ctx context.Context, proc *Process) (body string, evicted bool, screening tailScreening) {
	proc.publishMu.Lock()
	defer proc.publishMu.Unlock()
	projection := r.projectWindow(ctx, proc, 0)
	if !projection.Screened {
		return "", projection.Truncated, tailFailed
	}
	return RenderChunks(projection.Chunks), projection.Truncated, tailScreened
}

// screenedOrSuppressed withholds text whose screening was attempted and failed.
func screenedOrSuppressed(text string, screening tailScreening) string {
	if screening == tailFailed {
		return captureUnavailableText
	}
	return text
}

func processCaptureScope(proc *Process) captureprojection.Scope {
	return captureprojection.ScopeFor(proc.ProjectID, proc.RootSessionID, proc.SessionID)
}

// ProjectScreen derives terminal text and raster data from one screened grid.
func (r *Output) ProjectScreen(
	ctx context.Context, scope captureprojection.Scope, screen ScreenSnapshot,
) (ScreenSnapshot, error) {
	if r == nil {
		return ScreenSnapshot{}, captureprojection.ErrUnavailable
	}
	r.jobs.mu.Lock()
	projector := r.projector
	r.jobs.mu.Unlock()
	if projector == nil {
		return ScreenSnapshot{}, captureprojection.ErrUnavailable
	}
	lines, _, err := projector.Grid(ctx, scope, "capture.terminal", screen.Lines)
	if err != nil {
		return ScreenSnapshot{}, err
	}
	screen.Lines = lines
	return screen, nil
}

// ProjectCapturedText screens capture metadata such as artifact captions with
// the same scope as the captured bytes.
func (r *Output) ProjectCapturedText(
	ctx context.Context, projectID, rootSessionID, sessionID, label, value string,
) (string, error) {
	if r == nil {
		return "", captureprojection.ErrUnavailable
	}
	r.jobs.mu.Lock()
	projector := r.projector
	r.jobs.mu.Unlock()
	if projector == nil {
		return "", captureprojection.ErrUnavailable
	}
	projected, err := projector.Text(ctx, captureprojection.Scope{
		ProjectID: projectID, RootSessionID: rootSessionID, SessionID: sessionID,
	}, label, value)
	return projected.Value, err
}

func joinOutputChunks(chunks []OutputChunk) string {
	var out strings.Builder
	for _, chunk := range chunks {
		out.WriteString(chunk.Text)
	}
	return out.String()
}
