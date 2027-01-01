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
	mu        sync.Mutex
	last      uint64
	forgotten map[string]outputRange
}

type outputRange struct {
	first, last uint64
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

// forget notes, for a job the table lets go, where its output ended.
func (b *RingBuffer) forget(handle string) {
	b.sequence.mu.Lock()
	defer b.sequence.mu.Unlock()
	if b.sequence.forgotten == nil {
		b.sequence.forgotten = map[string]outputRange{}
	}
	b.sequence.forgotten[handle] = b.numbers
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

// OutputTask bounds one job's rows. Bytes before Head are no longer retained or
// were never screened, the last of them in chunk Evicted. Bytes from Held to End are written but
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

// lastOutput is, by session, the number of the last chunk its jobs have written.
func (r *processTable) lastOutput() map[string]uint64 {
	r.mu.Lock()
	sequences := maps.Clone(r.sequences)
	r.mu.Unlock()
	last := make(map[string]uint64, len(sequences))
	for sessionID, sequence := range sequences {
		last[sessionID] = sequence.current()
	}
	return last
}

// OutputWindow limits projection to the jobs and numbers a statement can see.
type OutputWindow struct {
	// Running holds every job the statement knows and whether it ran then. Nil
	// admits every current job as its writers are now.
	Running map[string]bool
	Last    uint64
	// Placed holds the last number of every visible job this host has held,
	// including jobs in drain or already dropped. Zero means no output.
	Placed map[string]uint64
}

// Window stops before the first write of any job outside the pinned database
// snapshot. A reader resuming by sequence must never skip an intervening job,
// even when that job has already lost its buffer.
func (r *Output) Window(sessionID string, running map[string]bool, last uint64) OutputWindow {
	window := OutputWindow{Running: running, Last: last, Placed: make(map[string]uint64)}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	sequence := r.jobs.sequences[sessionID]
	if sequence == nil {
		return window
	}
	sequence.mu.Lock()
	defer sequence.mu.Unlock()
	include := func(handle string, bounds outputRange) {
		if _, known := running[handle]; known || running == nil {
			window.Placed[handle] = bounds.last
		} else if bounds.first > 0 {
			window.Last = min(window.Last, bounds.first-1)
		}
	}
	for handle, proc := range r.jobs.ownedProcessesLocked(sessionID) {
		if proc.buffer != nil && proc.buffer.sequence == sequence {
			include(handle, proc.buffer.numbers)
		}
	}
	for handle, bounds := range sequence.forgotten {
		include(handle, bounds)
	}
	return window
}

// Rows reads the retained output of the session's jobs in sequence order. With
// no handles it reads every visible job. What a job writes after the window belongs to
// a later read, so all tasks end at the same number. A chunk ending in the start
// of a protected value stays back, with everything after it from its job, until
// the value is complete or the output ends, because a delivered row cannot be
// screened again.
func (r *Output) Rows(ctx context.Context, sessionID string, window OutputWindow, handles ...string) (OutputRows, error) {
	out := OutputRows{Epoch: r.epoch, Through: window.Last}
	for _, job := range r.jobs.outputJobs(sessionID, window.Running, handles) {
		rows, err := r.jobRows(ctx, job.proc, window.Last, &job.OutputTask)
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
	// Chunks that begin in output no screening saw are lost like dropped ones.
	for len(retained) > 0 && retained[0].Cursor < projection.unseen {
		task.Head, task.Evicted = retained[0].Cursor+int64(len(retained[0].Text)), retained[0].Seq
		retained = retained[1:]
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
