package command

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// EndedJobReport is what the host reported of a job's end. Line says only how it
// ended. WithOutput reports that Report holds the last
// bgprocess.ReportedOutputBytes of the output.
type EndedJobReport struct {
	Report, Line string
	WithOutput   bool
}

// ProgramEndedJob tells of a job whose end the program waited for. NextCalls read
// its output when Report does not hold all of it.
type ProgramEndedJob struct {
	Handle    string           `json:"handle"`
	Report    string           `json:"report,omitempty"`
	NextCalls []toolreach.Call `json:"next_calls,omitempty"`
	line      string
}

// endedJobs tells of each job that the program waited for. It leaves out a job
// for which it has neither all the output nor the place to read it, so its end
// stays owed.
func (r *ProgramRuntime) endedJobs(ctx context.Context, run *programRun, handles []string) []ProgramEndedJob {
	session, reach := run.tc.Identity.SessionID, programRunOutputReach(ctx, run)
	jobs := make([]ProgramEndedJob, 0, len(handles))
	for _, handle := range handles {
		var ended EndedJobReport
		if r.EndedJob != nil {
			var err error
			if ended, err = r.EndedJob(ctx, session, handle); err != nil {
				slog.WarnContext(ctx, "how a job ended cannot be read", "session_id", session, "handle", handle, "error", err)
			}
		}
		job := ProgramEndedJob{Handle: handle, Report: ended.Report, line: ended.Line}
		written, known := writtenOutput(ctx, r.Supervisor.Background, session, handle)
		if ended.Report == "" || !known || written > 0 && !(ended.WithOutput && written <= bgprocess.ReportedOutputBytes) {
			job.NextCalls = outputRead(reach, handle)
			if job.NextCalls == nil {
				continue
			}
		}
		jobs = append(jobs, job)
	}
	return jobs
}

// writtenOutput is the size of all output of a job, if the host still holds it.
func writtenOutput(ctx context.Context, background *bgprocess.Registry, session, handle string) (size int, known bool) {
	snapshot, err := background.Output.ReadCommandOutput(ctx, session, handle, 0)
	if err != nil || snapshot.Output.Truncated {
		return 0, false
	}
	for _, chunk := range snapshot.Output.Chunks {
		size += len(chunk.Text)
	}
	return size, true
}

// outputRead is the call that reads a job's output, or nothing when this turn
// cannot make it.
func outputRead(reach toolreach.Request, handle string) []toolreach.Call {
	if reach.RecordsDatabase(recordrelations.Output) == "" {
		return nil
	}
	read := schema.RecordRead(recordrelations.Output, map[string]string{"task_id": handle}, "end_offset", "text")
	if read == "" {
		return nil
	}
	call, ok := reach.RecordCall(read + " ORDER BY seq")
	if !ok {
		return nil
	}
	return []toolreach.Call{call}
}

// fitEndedJobs fits what the result tells of the jobs into limit: first the
// longest reports of jobs whose output can be read become a line, then the last
// jobs are left out.
func fitEndedJobs(jobs []ProgramEndedJob, limit int) []ProgramEndedJob {
	size := func(job ProgramEndedJob) int {
		encoded, err := literaljson.Marshal(job)
		if err != nil {
			return limit + 1
		}
		return len(encoded) + 1
	}
	fitted, total := slices.Clone(jobs), 0
	longest := make([]int, len(jobs))
	for i, job := range jobs {
		longest[i] = i
		total += size(job)
	}
	slices.SortStableFunc(longest, func(a, b int) int { return cmp.Compare(len(jobs[b].Report), len(jobs[a].Report)) })
	for _, i := range longest {
		if total <= limit {
			return fitted
		}
		if job := &fitted[i]; len(job.NextCalls) > 0 && len(job.line) < len(job.Report) {
			total -= size(*job)
			job.Report = job.line
			total += size(*job)
		}
	}
	for total > limit {
		last := len(fitted) - 1
		total -= size(fitted[last])
		fitted = fitted[:last]
	}
	return fitted
}
