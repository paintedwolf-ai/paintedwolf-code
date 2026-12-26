package workercompletion

import (
	"context"
	"log/slog"
	"strings"
)

// RecordedChanges is what source history holds for a job: the tools whose
// calls changed files, whatever the calls were named or returned.
type RecordedChanges struct {
	Tools []string
	Err   error
}

// RecordedChangeReader names the tools whose calls changed files for a job run
// in a session. Names returned with an error are a floor.
type RecordedChangeReader func(ctx context.Context, projectID, sessionID, jobID string) ([]string, error)

// Read reads one job's recorded changes. Without a reader nothing is recorded.
func (read RecordedChangeReader) Read(ctx context.Context, projectID, sessionID, jobID string) RecordedChanges {
	if read == nil || strings.TrimSpace(jobID) == "" {
		return RecordedChanges{}
	}
	names, err := read(ctx, projectID, sessionID, jobID)
	if err != nil {
		slog.WarnContext(ctx, "read worker's recorded changes", "component", "worker_completion", "job_id", jobID, "error", err)
	}
	return RecordedChanges{Tools: names, Err: err}
}

// WithRecordedChanges names the tools that changed files.
func (p WorkerCompletionProof) WithRecordedChanges(changes RecordedChanges) WorkerCompletionProof {
	p.MutationTools = append([]string(nil), changes.Tools...)
	return p
}
