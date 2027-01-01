package bgprocess

import (
	"context"
	"errors"
)

// ProcessOutputState summarizes screened retained-output cursors for a process_output watch.
type ProcessOutputState struct {
	Lost             bool
	Running          bool
	HasExit          bool
	ExitCode         int
	Head             int64
	NextCursor       int64
	ProcessEndCursor int64
	HasProcessBytes  bool
	Truncated        bool
}

// SetWatchOutputHook registers a callback invoked whenever screened output advances,
// a handle exits, or a handle is evicted/disposed. Once evictCtx has ended, the
// handles dropped by shutdown are not reported: no watch can be evaluated then.
func (r *Output) SetWatchOutputHook(evictCtx context.Context, fn func(ctx context.Context, sessionID, handle string)) {
	r.setChangeHooks(evictCtx, func() { r.watchOutput = fn })
}

// SetChangedHook registers what learns of every change of a session's commands.
// beyondOutput says that more than the output of one that already wrote changed.
func (r *Output) SetChangedHook(evictCtx context.Context, fn func(sessionID string, beyondOutput bool)) {
	r.setChangeHooks(evictCtx, func() { r.changed = fn })
}

func (r *Output) setChangeHooks(evictCtx context.Context, set func()) {
	if r == nil {
		return
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	set()
	r.jobs.onHandleEvicted = nil
	if r.watchOutput != nil || r.changed != nil {
		r.jobs.onHandleEvicted = func(sessionID, handle string) {
			if evictCtx.Err() != nil {
				return
			}
			r.notifyChanged(evictCtx, sessionID, handle, true)
		}
	}
}

func (r *Output) notifyChanged(ctx context.Context, sessionID, handle string, beyondOutput bool) {
	if r == nil || sessionID == "" || handle == "" {
		return
	}
	r.jobs.mu.Lock()
	watch, changed := r.watchOutput, r.changed
	r.jobs.mu.Unlock()
	if watch != nil {
		watch(ctx, sessionID, handle)
	}
	if changed != nil {
		changed(sessionID, beyondOutput)
	}
}

// InspectProcessOutput screens retained output for handle and reports process-origin cursor progress.
func (r *Output) InspectProcessOutput(ctx context.Context, sessionID, handle string, since int64) (ProcessOutputState, error) {
	if r == nil {
		return ProcessOutputState{Lost: true}, nil
	}
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		if errors.Is(err, ErrProcessNotFound) {
			return ProcessOutputState{Lost: true}, nil
		}
		return ProcessOutputState{}, err
	}
	running, hasExit, exitCode, _, _ := r.jobs.exitState(proc)

	proc.publishMu.Lock()
	projection := r.projectWindow(ctx, proc, 0)
	proc.publishMu.Unlock()

	state := ProcessOutputState{
		Running:    running,
		HasExit:    hasExit,
		ExitCode:   exitCode,
		Head:       projection.Head,
		NextCursor: projection.Next,
		Truncated:  projection.Truncated || since < projection.Head,
	}
	if !projection.Screened || projection.Empty {
		return state, nil
	}
	floor := max(since, projection.Head)
	for _, chunk := range projection.retained {
		if chunk.HostOrigin || chunk.Text == "" || chunk.Cursor >= projection.Next {
			continue
		}
		end := min(chunk.Cursor+int64(len(chunk.Text)), projection.Next)
		if end <= floor {
			continue
		}
		state.HasProcessBytes = true
		if end > state.ProcessEndCursor {
			state.ProcessEndCursor = end
		}
	}
	return state, nil
}
