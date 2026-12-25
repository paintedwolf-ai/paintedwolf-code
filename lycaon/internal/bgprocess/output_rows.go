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
	return newRingBuffer(r.ringBufferBytes, r.jobs.sessionSequence(sessionID), r.mono)
}

// OutputRow is one retained chunk. Offsets count source bytes, so they stay
// put when screening changes the length of Text.
type OutputRow struct {
	Seq               uint64
	TaskID            string
	Offset, EndOffset int64
	Text              string
}

// OutputTask bounds one job's rows. Bytes before Head are no longer retained,
// the last of them in chunk Evicted. Bytes from Held to End are written but
// kept back, the first of them in chunk HeldSeq.
type OutputTask struct {
	ID               string
	Head, Held, End  int64
	Evicted, HeldSeq uint64
	// Ended means the job writes nothing more.
	Ended bool
}

// OutputRows is one read of a session's output. Every written byte of a task
// is in Rows or outside its bounds.
type OutputRows struct {
	Epoch string
	// Through is the last number before the first chunk kept back. It never
	// moves back.
	Through uint64
	Tasks   []OutputTask
	Rows    []OutputRow
}

// ByNumber keeps back also the rows of other jobs after Through, for a reader
// that continues from the last number it saw and would otherwise pass over
// what is held now.
func (o OutputRows) ByNumber() OutputRows {
	out := OutputRows{Epoch: o.Epoch, Through: o.Through, Tasks: slices.Clone(o.Tasks)}
	for _, row := range o.Rows {
		if row.Seq <= o.Through {
			out.Rows = append(out.Rows, row)
			continue
		}
		task := &out.Tasks[slices.IndexFunc(out.Tasks, func(task OutputTask) bool { return task.ID == row.TaskID })]
		if row.Offset < task.Held {
			task.Held, task.HeldSeq = row.Offset, row.Seq
		}
	}
	return out
}

// Rows reads the retained output of the session's jobs in sequence order. With
// no handles it reads every job. A chunk ending in the start of a protected
// value stays back, with everything after it from its job, until the value is
// complete or its output ends, because a delivered row cannot be screened again.
func (r *Output) Rows(ctx context.Context, sessionID string, handles ...string) (OutputRows, error) {
	// The number comes first: a job that starts after it writes later ones.
	out := OutputRows{Epoch: r.epoch, Through: r.jobs.sessionSequence(sessionID).current()}
	for _, job := range r.jobs.outputJobs(sessionID, handles) {
		rows, err := r.jobRows(ctx, job.proc, &job.OutputTask)
		if err != nil {
			return OutputRows{}, fmt.Errorf("read output of %s: %w", job.ID, err)
		}
		if job.HeldSeq > 0 {
			out.Through = min(out.Through, job.HeldSeq-1)
		}
		out.Tasks = append(out.Tasks, job.OutputTask)
		out.Rows = append(out.Rows, rows...)
	}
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
		jobs = append(jobs, outputJob{OutputTask: OutputTask{ID: handle, Ended: proc.buffer.isClosed()}, proc: proc})
	}
	slices.SortFunc(jobs, func(a, b outputJob) int { return cmp.Compare(a.ID, b.ID) })
	return jobs
}

// jobRows returns the job's rows and sets the bounds of its task.
func (r *Output) jobRows(ctx context.Context, proc *Process, task *OutputTask) ([]OutputRow, error) {
	proc.publishMu.Lock()
	projection := r.projectWindow(ctx, proc, 0)
	proc.publishMu.Unlock()
	if projection.Limit != nil {
		return nil, projection.Limit
	}
	if !projection.Screened {
		return nil, captureprojection.ErrUnavailable
	}
	task.Head, task.Held, task.End = projection.Next, projection.Next, projection.Next
	task.Evicted = proc.buffer.lastEvicted()
	if projection.Empty {
		return nil, nil
	}
	first := projection.retained[0]
	// The buffer may have dropped more since this window was taken.
	task.Head, task.Evicted = first.Cursor, min(task.Evicted, first.Seq-1)
	pending := projection.Next
	if !task.Ended {
		begun, err := r.begunValue(ctx, proc, joinOutputChunks(projection.retained))
		if err != nil {
			return nil, err
		}
		pending -= int64(begun)
	}
	screened := make(map[uint64]string, len(projection.Chunks))
	for _, chunk := range projection.Chunks {
		screened[chunk.Seq] = chunk.Text
	}
	var rows []OutputRow
	for _, chunk := range projection.retained {
		end := chunk.Cursor + int64(len(chunk.Text))
		if end > pending {
			task.Held, task.HeldSeq = chunk.Cursor, chunk.Seq
			break
		}
		rows = append(rows, OutputRow{Seq: chunk.Seq, TaskID: task.ID, Offset: chunk.Cursor, EndOffset: end, Text: screened[chunk.Seq]})
	}
	return rows, nil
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

// finishOutput releases what is held back once a job's writers have ended.
func (r *Output) finishOutput(ctx context.Context, proc *Process) {
	if proc.buffer.Close() {
		r.publishStream(ctx, proc, "stdout", proc.buffer.Head())
	}
}
