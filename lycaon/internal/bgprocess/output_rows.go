package bgprocess

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/captureprojection"
)

// outputSequence numbers the chunks of one session across all its jobs.
type outputSequence struct {
	mu   sync.Mutex
	last uint64
}

func (s *outputSequence) current() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// sessionSequence outlives the session's jobs, so a number is never used twice.
func (r *processTable) sessionSequence(sessionID string) *outputSequence {
	r.mu.Lock()
	defer r.mu.Unlock()
	sequence := r.sequences[sessionID]
	if sequence == nil {
		sequence = &outputSequence{}
		r.sequences[sessionID] = sequence
	}
	return sequence
}

func (r *Output) newBuffer(sessionID string) *RingBuffer {
	return newSessionBuffer(r.ringBufferBytes, r.jobs.sessionSequence(sessionID), r.mono)
}

// OutputRow is one retained chunk. Offsets count source bytes, so they stay
// put when screening changes the length of Text.
type OutputRow struct {
	Seq               uint64
	TaskID            string
	Offset, EndOffset int64
	Text              string
}

// OutputTask bounds one job's rows. Bytes before Head are no longer retained.
type OutputTask struct {
	ID   string
	Head int64
	// Ended means no row will follow.
	Ended bool
}

// OutputRows is one read of a session's output. Every row up to Through is
// either in Rows or lost before its task's Head.
type OutputRows struct {
	Epoch string
	// Through never moves back.
	Through uint64
	Tasks   []OutputTask
	Rows    []OutputRow
}

// Rows reads the retained output of the session's jobs in sequence order. With
// no handles it reads every job. A chunk ending in the start of a protected
// value stays back, with everything after it, until the value is complete or
// the job ends, because a delivered row cannot be screened again.
func (r *Output) Rows(ctx context.Context, sessionID string, handles ...string) (OutputRows, error) {
	jobs := r.jobs.outputJobs(sessionID, handles)
	out := OutputRows{Epoch: r.epoch, Through: r.jobs.sessionSequence(sessionID).current()}
	for _, job := range jobs {
		rows, held, err := r.jobRows(ctx, job.proc, &job.OutputTask)
		if err != nil {
			return OutputRows{}, fmt.Errorf("read output of %s: %w", job.ID, err)
		}
		if held > 0 {
			out.Through = min(out.Through, held-1)
		}
		out.Tasks = append(out.Tasks, job.OutputTask)
		out.Rows = append(out.Rows, rows...)
	}
	out.Rows = slices.DeleteFunc(out.Rows, func(row OutputRow) bool { return row.Seq > out.Through })
	slices.SortFunc(out.Rows, func(a, b OutputRow) int { return cmp.Compare(a.Seq, b.Seq) })
	return out, nil
}

type outputJob struct {
	OutputTask
	proc *Process
}

func (r *processTable) outputJobs(sessionID string, handles []string) []outputJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var jobs []outputJob
	for handle, proc := range r.sessions[strings.TrimSpace(sessionID)] {
		if proc.kind == processKindPTY || len(handles) > 0 && !slices.Contains(handles, handle) {
			continue
		}
		jobs = append(jobs, outputJob{OutputTask: OutputTask{ID: handle, Ended: proc.hasExit}, proc: proc})
	}
	slices.SortFunc(jobs, func(a, b outputJob) int { return cmp.Compare(a.ID, b.ID) })
	return jobs
}

// jobRows returns the job's rows and the sequence of the first one held back.
func (r *Output) jobRows(ctx context.Context, proc *Process, task *OutputTask) (rows []OutputRow, held uint64, err error) {
	proc.publishMu.Lock()
	projection := r.projectWindow(ctx, proc, 0)
	proc.publishMu.Unlock()
	if projection.Limit != nil {
		return nil, 0, projection.Limit
	}
	if !projection.Screened {
		return nil, 0, captureprojection.ErrUnavailable
	}
	if projection.Empty {
		task.Head = projection.Next
		return nil, 0, nil
	}
	task.Head = projection.retained[0].Cursor
	pending := projection.Next
	if !task.Ended {
		begun, err := r.begunValue(ctx, proc, joinOutputChunks(projection.retained))
		if err != nil {
			return nil, 0, err
		}
		pending -= int64(begun)
	}
	screened := make(map[uint64]string, len(projection.Chunks))
	for _, chunk := range projection.Chunks {
		screened[chunk.Seq] = chunk.Text
	}
	for _, chunk := range projection.retained {
		end := chunk.Cursor + int64(len(chunk.Text))
		if end > pending {
			return rows, chunk.Seq, nil
		}
		rows = append(rows, OutputRow{Seq: chunk.Seq, TaskID: task.ID, Offset: chunk.Cursor, EndOffset: end, Text: screened[chunk.Seq]})
	}
	return rows, 0, nil
}

func (r *Output) begunValue(ctx context.Context, proc *Process, text string) (int, error) {
	r.jobs.mu.Lock()
	projector := r.projector
	r.jobs.mu.Unlock()
	memory, err := r.screenMemory()
	if err != nil {
		return 0, err
	}
	return projector.BegunValue(ctx, processCaptureScope(proc), text, memory)
}

// finishOutput releases held characters once a job's writers have ended.
func (r *Output) finishOutput(ctx context.Context, proc *Process) {
	if proc.buffer.Flush() {
		r.publishStream(ctx, proc, "stdout", proc.buffer.Head())
	}
}
