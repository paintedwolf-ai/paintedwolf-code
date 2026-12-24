package processcontrol

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/pkg/api"
)

// StopBackgroundProcess requests termination through the shared command registry.
func (m *Service) StopBackgroundProcess(sessionID, handle string) (*api.BackgroundProcessStopResult, error) {
	if m == nil || m.Background == nil {
		return nil, fmt.Errorf("background registry unavailable")
	}
	return m.Background.Lifecycle.Stop(sessionID, handle, bgprocess.TerminationStoppedByUser)
}

// ListBackgroundProcesses returns visible processes for session recovery.
func (m *Service) ListBackgroundProcesses(ctx context.Context, sessionID string) []api.BackgroundProcess {
	if m == nil || m.Background == nil {
		return nil
	}
	processes := m.Background.Output.List(ctx, sessionID)
	budget := 32768 / max(1, len(processes))
	for i := range processes {
		output, err := m.GetBackgroundProcessOutput(ctx, sessionID, processes[i].ProcessID)
		if err != nil {
			continue
		}
		capBackgroundOutput(output, budget)
		processes[i].Output = output
	}
	return processes
}

// GetBackgroundProcessOutput returns the bounded retained output tail of one visible process.
func (m *Service) GetBackgroundProcessOutput(ctx context.Context, sessionID, handle string) (*api.BackgroundProcessOutput, error) {
	if m == nil || m.Background == nil {
		return nil, fmt.Errorf("background registry unavailable")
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
