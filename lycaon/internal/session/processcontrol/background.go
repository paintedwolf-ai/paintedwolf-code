package processcontrol

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/pkg/api"
)

const pythonPreviewStopTimeout = 5 * time.Second

// StopBackgroundProcess requests termination through the shared command registry.
func (m *Service) StopBackgroundProcess(sessionID, handle string) (*api.BackgroundProcessStopResult, error) {
	if m == nil {
		return nil, fmt.Errorf("background registry unavailable")
	}
	if m.pythonPreviews != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), pythonPreviewStopTimeout)
		err := m.pythonPreviews.StopPythonPreviewJobForSession(stopCtx, sessionID, handle)
		cancel()
		if err == nil {
			return &api.BackgroundProcessStopResult{ProcessID: handle, StopRequested: true, Running: false}, nil
		}
		if !errors.Is(err, pythonadmission.ErrPreviewJobNotFound) {
			return nil, err
		}
	}
	if m.Background == nil {
		return nil, fmt.Errorf("background registry unavailable")
	}
	if isHeldHandle(handle) {
		if result, err := m.Held.Stop(sessionID, handle); err == nil {
			return &api.BackgroundProcessStopResult{ProcessID: result.Handle, StopRequested: result.Running, Running: result.Running}, nil
		}
	}
	return m.Background.Lifecycle.Stop(sessionID, handle, bgprocess.TerminationStoppedByUser)
}

// ListBackgroundProcesses returns visible processes for session recovery.
func (m *Service) ListBackgroundProcesses(ctx context.Context, sessionID string) []api.BackgroundProcess {
	if m == nil {
		return nil
	}
	var processes []api.BackgroundProcess
	if m.Background != nil {
		processes = m.Background.Output.List(ctx, sessionID)
		budget := 32768 / max(1, len(processes))
		for i := range processes {
			output, err := m.GetBackgroundProcessOutput(ctx, sessionID, processes[i].ProcessID)
			if err != nil {
				continue
			}
			capBackgroundOutput(output, budget)
			processes[i].Output = output
		}
	}
	if m.Held != nil {
		for _, held := range m.Held.List(sessionID) {
			if output, ok := m.heldCallOutput(sessionID, held.ProcessID); ok {
				held.Output = output
			}
			processes = append(processes, held)
		}
	}
	if m.pythonPreviews != nil {
		for _, rec := range m.pythonPreviews.ActivePythonPreviewJobsForSession(sessionID) {
			if !rec.Active {
				continue
			}
			line := fmt.Sprintf("Serving preview %s on http://%s (directory: %s)\n", rec.JobID, rec.Address, rec.Directory)
			processes = append(processes, api.BackgroundProcess{
				ProcessID: rec.JobID,
				Running:   true,
				Output: &api.BackgroundProcessOutput{
					ProcessID: rec.JobID,
					Running:   true,
					Chunks:    []api.BackgroundProcessChunk{{Offset: 0, Stream: "stdout", Text: line}},
				},
			})
		}
	}
	return processes
}

// GetBackgroundProcessOutput returns the bounded retained output tail of one visible process.
func (m *Service) GetBackgroundProcessOutput(ctx context.Context, sessionID, handle string) (*api.BackgroundProcessOutput, error) {
	if m == nil {
		return nil, fmt.Errorf("background registry unavailable")
	}
	if m.pythonPreviews != nil {
		for _, rec := range m.pythonPreviews.ActivePythonPreviewJobsForSession(sessionID) {
			if rec.Active && rec.JobID == handle {
				line := fmt.Sprintf("Serving preview %s on http://%s (directory: %s)\n", rec.JobID, rec.Address, rec.Directory)
				return &api.BackgroundProcessOutput{
					ProcessID: rec.JobID,
					Running:   true,
					Chunks:    []api.BackgroundProcessChunk{{Offset: 0, Stream: "stdout", Text: line}},
				}, nil
			}
		}
	}
	if m.Background == nil {
		return nil, fmt.Errorf("background registry unavailable")
	}
	if isHeldHandle(handle) {
		if output, ok := m.heldCallOutput(sessionID, handle); ok {
			return output, nil
		}
	}
	output, err := m.Background.Output.ReadOutput(ctx, sessionID, handle)
	if err != nil {
		return nil, err
	}
	capBackgroundOutput(&output, 8192)
	return &output, nil
}

// Cut only after screening: a preview cannot expose a fragment of a secret.
func capBackgroundOutput(output *api.BackgroundProcessOutput, budget int) {
	remaining := budget
	chunks := make([]api.BackgroundProcessChunk, len(output.Chunks))
	copy(chunks, output.Chunks)
	first := len(chunks)
	for first > 0 && remaining > 0 {
		first--
		text := chunks[first].Text
		if len(text) > remaining {
			start := len(text) - remaining
			for start < len(text) && !utf8.RuneStart(text[start]) {
				start++
			}
			chunks[first].Text = text[start:]
			output.Truncated = true
		}
		remaining -= len(chunks[first].Text)
	}
	if first > 0 {
		output.Truncated = true
	}
	output.Chunks = chunks[first:]
}
