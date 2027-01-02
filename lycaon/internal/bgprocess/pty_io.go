package bgprocess

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/workcount"
)

// WritePTY writes bytes to the pty main of a live handle.
func (r *Terminal) WritePTY(sessionID, handle string, data []byte) error {
	_, err := r.WritePTYCount(sessionID, handle, data)
	return err
}

// WritePTYCount returns the accepted prefix even when the writer also reports an error.
func (r *Terminal) WritePTYCount(sessionID, handle string, data []byte) (int, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return 0, err
	}
	r.jobs.mu.Lock()
	running := proc.running
	livenessUnknown := proc.livenessUnknown
	pty := proc.pty
	kind := proc.kind
	r.jobs.mu.Unlock()
	if kind != processKindPTY || pty == nil {
		return 0, fmt.Errorf("%w: handle %s", ErrNotPTY, handle)
	}
	if !running || livenessUnknown {
		return 0, ErrProcessNotRunning
	}
	n, err := pty.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

// ReadPTY returns incremental main output since the handle's last read cursor,
// waiting until idle quiescence, timeout, or process exit.
func (r *Terminal) ReadPTY(ctx context.Context, sessionID, handle string, opts PTYReadOpts) (PTYReadResult, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return PTYReadResult{}, err
	}
	r.jobs.mu.Lock()
	kind := proc.kind
	r.jobs.mu.Unlock()
	if kind != processKindPTY {
		return PTYReadResult{}, fmt.Errorf("%w: handle %s", ErrNotPTY, handle)
	}

	idle := opts.Idle
	if idle <= 0 {
		idle = DefaultPTYIdle
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultPTYReadTimeout
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = r.ringBufferBytes
	}

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(ptyReadPoll)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "bgprocess.Terminal.ReadPTY", ptyReadPoll)
	defer tick.Stop()

	r.jobs.mu.Lock()
	startCursor := proc.readCursor
	r.jobs.mu.Unlock()
	var text strings.Builder
	var truncated bool
	var pageContinuation bool
	var evictedBytes int64
	var availableThrough int64
	startedAt := time.Now()
	var lastGrowth time.Time
	gotData := false

	drain := func() {
		r.jobs.mu.Lock()
		defer r.jobs.mu.Unlock()
		remain := maxBytes - text.Len()
		if remain <= 0 {
			availableThrough = proc.buffer.NextCursor()
			if proc.readCursor < availableThrough {
				truncated = true
				pageContinuation = true
			}
			return
		}
		chunk, next, available, evicted := proc.buffer.ReadPage(proc.readCursor, remain)
		availableThrough = available
		if evicted > 0 {
			evictedBytes += evicted
		}
		if chunk == "" && evicted == 0 {
			if proc.readCursor < available {
				truncated = true
				pageContinuation = true
			}
			return
		}
		text.WriteString(chunk)
		proc.readCursor = next
		if next < available {
			truncated = true
			pageContinuation = true
		}
		if evicted > 0 {
			truncated = true
		}
		gotData = true
		lastGrowth = time.Now()
	}

	settledAtDeadline := func() bool {
		if pageContinuation {
			return false
		}
		if gotData {
			return time.Since(lastGrowth) >= idle
		}
		return time.Since(startedAt) >= idle
	}

	for {
		drain()
		r.jobs.mu.Lock()
		exited := proc.hasExit || proc.livenessUnknown
		r.jobs.mu.Unlock()

		if pageContinuation {
			return r.ptyReadResult(proc, text.String(), truncated, pageContinuation, evictedBytes, startCursor, availableThrough, false), nil
		}
		if gotData && time.Since(lastGrowth) >= idle {
			return r.ptyReadResult(proc, text.String(), truncated, pageContinuation, evictedBytes, startCursor, availableThrough, true), nil
		}
		if exited {
			drain()
			return r.ptyReadResult(proc, text.String(), truncated, pageContinuation, evictedBytes, startCursor, availableThrough, !pageContinuation), nil
		}
		if !time.Now().Before(deadline) {
			return r.ptyReadResult(proc, text.String(), truncated, pageContinuation, evictedBytes, startCursor, availableThrough, settledAtDeadline()), nil
		}

		remain := time.Until(deadline)
		if remain <= 0 {
			return r.ptyReadResult(proc, text.String(), truncated, pageContinuation, evictedBytes, startCursor, availableThrough, settledAtDeadline()), nil
		}
		select {
		case <-proc.done:
			drain()
			return r.ptyReadResult(proc, text.String(), truncated, pageContinuation, evictedBytes, startCursor, availableThrough, !pageContinuation), nil
		case <-ticker.C:
			tick.Wake()
		case <-time.After(remain):
			drain()
			r.jobs.mu.Lock()
			exited := proc.hasExit || proc.livenessUnknown
			r.jobs.mu.Unlock()
			settled := (exited || settledAtDeadline()) && !pageContinuation
			return r.ptyReadResult(proc, text.String(), truncated, pageContinuation, evictedBytes, startCursor, availableThrough, settled), nil
		}
	}
}

func (r *Terminal) ptyReadResult(proc *Process, text string, truncated, pageContinuation bool, evictedBytes, startCursor, availableThrough int64, outputSettled bool) PTYReadResult {
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if availableThrough == 0 {
		availableThrough = proc.buffer.NextCursor()
	}
	exited := proc.hasExit || proc.livenessUnknown
	if !exited && proc.buffer != nil && proc.readCursor < proc.buffer.NextCursor() {
		outputSettled = false
	}
	out := PTYReadResult{
		Text:                   text,
		BytesReturned:          len(text),
		Truncated:              truncated || evictedBytes > 0,
		PageContinuation:       pageContinuation,
		EvictedBytes:           evictedBytes,
		StartCursor:            startCursor,
		NextCursor:             proc.readCursor,
		AvailableThroughCursor: availableThrough,
		OutputSettled:          outputSettled,
		Running:                proc.running,
		Liveness:               proc.livenessLocked(),
		Boundary:               proc.boundary,
		Report:                 proc.facts.Report,
		Network:                proc.facts.MediatedNetwork(),
		Refusals:               proc.facts.Refusals(),
	}
	if proc.hasExit {
		code := proc.exitCode
		out.ExitCode = &code
	}
	return out
}
