package bgprocess

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/captureprojection"
)

// outputSequence numbers the chunks of one session across all its jobs.
type outputSequence struct {
	mu   sync.Mutex
	last uint64
	// forgotten has the last number of each job the table let go.
	forgotten map[string]uint64
}

func (s *outputSequence) current() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// sessionSequence outlives the session's jobs, so a number is never used twice.
func (r *processTable) sessionSequence(sessionID string) *outputSequence {
	sessionID = strings.TrimSpace(sessionID)
	r.mu.Lock()
	defer r.mu.Unlock()
	sequence := r.sequences[sessionID]
	if sequence == nil {
		sequence = &outputSequence{}
		r.sequences[sessionID] = sequence
	}
	return sequence
}

func (r *processTable) peekSequence(sessionID string) *outputSequence {
	sessionID = strings.TrimSpace(sessionID)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sequences[sessionID]
}

// Forgotten reports the number of the last chunk of each job this run of the
// app no longer holds, or zero for one that wrote nothing.
func (r *Output) Forgotten(sessionID string) map[string]uint64 {
	_, forgotten := r.Position(sessionID)
	return forgotten
}

// Position captures the output number and the jobs already forgotten at it.
func (r *Output) Position(sessionID string) (uint64, map[string]uint64) {
	sequence := r.jobs.peekSequence(sessionID)
	if sequence == nil {
		return 0, nil
	}
	sequence.mu.Lock()
	defer sequence.mu.Unlock()
	return sequence.last, maps.Clone(sequence.forgotten)
}

// forget notes, for a job the table lets go, where its output ended.
func (b *RingBuffer) forget(handle string) {
	b.sequence.mu.Lock()
	defer b.sequence.mu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.forgottenHandle = handle
	last := b.evicted
	if len(b.chunks) > 0 {
		last = b.chunks[len(b.chunks)-1].Seq
	}
	if b.sequence.forgotten == nil {
		b.sequence.forgotten = map[string]uint64{}
	}
	b.sequence.forgotten[handle] = last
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
	// Unfinished counts the bytes after End that begin a character. They get
	// their number with the rest of it.
	Unfinished int64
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
	out := o
	out.Tasks, out.Rows = slices.Clone(o.Tasks), nil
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

// LastNumber is the number of the last chunk the session's jobs have written.
func (r *Output) LastNumber(sessionID string) uint64 {
	sequence := r.jobs.peekSequence(sessionID)
	if sequence == nil {
		return 0
	}
	return sequence.current()
}

// Rows reads the retained output of the session's jobs in sequence order. With
// no handles it reads every job. What a job writes after number last belongs to
// a later read, so all tasks end at the same number. A chunk ending in the start
// of a protected value stays back, with everything after it from its job, until
// the value is complete or the output ends, because a delivered row cannot be
// screened again.
func (r *Output) Rows(ctx context.Context, sessionID string, last uint64, handles ...string) (OutputRows, error) {
	return r.RowsAt(ctx, sessionID, last, nil, handles...)
}

// RowsAt uses the statement's job membership and running state. A nil map
// requests the current jobs and the end state of their writers.
func (r *Output) RowsAt(ctx context.Context, sessionID string, last uint64, running map[string]bool, handles ...string) (OutputRows, error) {
	out := OutputRows{Epoch: r.epoch, Through: last}
	for _, job := range r.jobs.outputJobs(sessionID, running, handles) {
		rows, err := r.jobRows(ctx, job.proc, last, &job.OutputTask)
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

func (r *processTable) outputJobs(sessionID string, running map[string]bool, handles []string) []outputJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var jobs []outputJob
	for handle, proc := range r.sessions[strings.TrimSpace(sessionID)] {
		if proc.kind == processKindPTY || len(handles) > 0 && !slices.Contains(handles, handle) {
			continue
		}
		active, seen := running[handle]
		if running == nil {
			active = !proc.buffer.isClosed()
		} else if !seen {
			continue
		}
		jobs = append(jobs, outputJob{OutputTask: OutputTask{ID: handle, Ended: !active}, proc: proc})
	}
	slices.SortFunc(jobs, func(a, b outputJob) int { return cmp.Compare(a.ID, b.ID) })
	return jobs
}

// jobRows returns the job's rows up to number last and sets the bounds of its
// task.
func (r *Output) jobRows(ctx context.Context, proc *Process, last uint64, task *OutputTask) ([]OutputRow, error) {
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
	task.Evicted, task.Unfinished = proc.buffer.lastEvicted(), proc.buffer.unfinished(projection.Next)
	if projection.Empty {
		return nil, nil
	}
	first := projection.retained[0]
	// The buffer may have dropped more since this window was taken.
	task.Head, task.Evicted = first.Cursor, min(task.Evicted, first.Seq-1)
	// Screen the whole retained window, but a later write cannot complete a
	// value that was still pending at the statement's output number.
	retained := projection.retained
	if n := sort.Search(len(retained), func(i int) bool { return retained[i].Seq > last }); n < len(retained) {
		task.End, task.Held, task.Unfinished = retained[n].Cursor, retained[n].Cursor, 0
		retained = retained[:n]
	}
	pending := task.End
	if !task.Ended && len(retained) != 0 {
		begun, err := r.begunValue(ctx, proc, joinOutputChunks(retained))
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
	for _, chunk := range retained {
		end := chunk.Cursor + int64(len(chunk.Text))
		if end > pending && task.HeldSeq == 0 {
			task.Held, task.HeldSeq = chunk.Cursor, chunk.Seq
		}
		if task.HeldSeq > 0 {
			continue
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
