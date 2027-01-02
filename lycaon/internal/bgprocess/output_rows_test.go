package bgprocess

import (
	"context"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

func outputRegistry(t *testing.T, ringBytes int, mono func() time.Duration) *Registry {
	t.Helper()
	reg := newTestRegistry(t, Config{RingBufferBytes: ringBytes, Mono: mono}, Hooks{})
	reg.Output.SetCaptureProjector(projectionProjector())
	return reg
}

func outputProcess(t *testing.T, reg *Registry, handle string) *Process {
	t.Helper()
	proc := &Process{
		Handle: handle, SessionID: "s1", ProjectID: "p1", RootSessionID: "s1", running: true,
		processRuntimeState: processRuntimeState{done: make(chan struct{})},
		processIOState:      processIOState{buffer: reg.Output.newBuffer("s1")},
	}
	reg.jobs.mu.Lock()
	if reg.jobs.sessions["s1"] == nil {
		reg.jobs.sessions["s1"] = map[string]*Process{}
	}
	reg.jobs.sessions["s1"][handle] = proc
	reg.jobs.mu.Unlock()
	t.Cleanup(func() { close(proc.done) })
	return proc
}

func endOutput(reg *Registry, proc *Process) {
	proc.buffer.Close()
	proc.buffer.Append("stdout", []byte("after the end"))
	reg.jobs.mu.Lock()
	proc.running, proc.hasExit = false, true
	reg.jobs.mu.Unlock()
}

func allRows(ctx context.Context, reg *Registry) (OutputRows, error) {
	return reg.Output.Rows(ctx, "s1", OutputWindow{Last: reg.jobs.lastOutput()["s1"]})
}

// outputReader takes the rows after its cursor, as an occurrence subscription does.
type outputReader struct {
	reg     *Registry
	through uint64
	end     map[string]int64
	text    map[string]string
	lost    map[string]int64
	byStart map[string]map[int64]OutputRow
}

func newOutputReader(reg *Registry) *outputReader {
	return &outputReader{reg: reg, end: map[string]int64{}, text: map[string]string{}, lost: map[string]int64{}, byStart: map[string]map[int64]OutputRow{}}
}

func (r *outputReader) read(t *testing.T) {
	t.Helper()
	got, err := allRows(t.Context(), r.reg)
	if err != nil {
		t.Fatalf("read rows: %v", err)
	}
	r.checkBounds(t, got)
	for _, task := range got.Tasks {
		if task.Ended && task.Held != task.End {
			t.Fatalf("ended task %+v holds output back", task)
		}
	}
	got = got.ByNumber()
	r.checkBounds(t, got)
	head := map[string]int64{}
	for _, task := range got.Tasks {
		head[task.ID] = task.Head
	}
	if got.Through < r.through {
		t.Fatalf("read moved back from seq %d to %d", r.through, got.Through)
	}
	last := uint64(0)
	for _, row := range got.Rows {
		if row.Seq <= last || row.Seq > got.Through {
			t.Fatalf("row %+v out of order after seq %d, through %d", row, last, got.Through)
		}
		last = row.Seq
		if r.byStart[row.TaskID] == nil {
			r.byStart[row.TaskID] = map[int64]OutputRow{}
		}
		seen, known := r.byStart[row.TaskID][row.Offset]
		if known && (seen.Seq != row.Seq || seen.EndOffset != row.EndOffset) {
			t.Fatalf("row identity moved: %+v then %+v", seen, row)
		}
		r.byStart[row.TaskID][row.Offset] = row
		if row.Seq <= r.through {
			if !known {
				t.Fatalf("row %+v appeared behind the reader at seq %d", row, r.through)
			}
			continue
		}
		if row.Offset != r.end[row.TaskID] {
			if row.Offset != head[row.TaskID] {
				t.Fatalf("row %+v leaves a gap after %d that is not a loss", row, r.end[row.TaskID])
			}
			r.lost[row.TaskID] += row.Offset - r.end[row.TaskID]
		}
		r.end[row.TaskID] = row.EndOffset
		r.text[row.TaskID] += row.Text
	}
	r.through = got.Through
}

// checkBounds requires each task's rows to reach from its Head to Held, so what
// is missing is exactly what the bounds say, whatever other tasks hold back.
func (r *outputReader) checkBounds(t *testing.T, got OutputRows) {
	t.Helper()
	at := map[string]int64{}
	for _, task := range got.Tasks {
		at[task.ID] = task.Head
		for _, seen := range r.byStart[task.ID] {
			if gone := seen.Offset < task.Head; gone != (seen.Seq <= task.Evicted) {
				t.Fatalf("task %+v disagrees with row %+v about what is gone", task, seen)
			}
		}
	}
	for _, row := range got.Rows {
		if row.Offset != at[row.TaskID] {
			t.Fatalf("row %+v does not follow %d", row, at[row.TaskID])
		}
		at[row.TaskID] = row.EndOffset
	}
	for _, task := range got.Tasks {
		if at[task.ID] != task.Held || (task.Held < task.End) != (task.HeldSeq > 0) {
			t.Fatalf("task %+v has rows to %d", task, at[task.ID])
		}
	}
}

// Over generated chunkings, interleavings, retention limits and read points, a
// reader gets each task's bytes once and in order, never a broken character
// and never the start of a protected value.
func TestOutputRowsAreContinuousAndScreenedInEverySchedule(t *testing.T) {
	pieces := []string{"plain words ", "é", "漢字", "🐺", " " + projectionSecret + " ", "line\n"}
	for seed := range uint64(300) {
		random := rand.New(rand.NewPCG(seed, 31))
		ringBytes := DefaultRingBufferBytes
		if seed%3 == 0 {
			ringBytes = 48
		}
		reg := outputRegistry(t, ringBytes, nil)
		reader := newOutputReader(reg)
		handles := []string{"a", "b"}
		procs, source, rest := map[string]*Process{}, map[string]string{}, map[string]string{}
		for _, handle := range handles {
			procs[handle] = outputProcess(t, reg, handle)
			for range 1 + random.IntN(6) {
				source[handle] += pieces[random.IntN(len(pieces))]
			}
			rest[handle] = source[handle]
		}
		for rest["a"] != "" || rest["b"] != "" {
			handle := handles[random.IntN(2)]
			if rest[handle] == "" {
				continue
			}
			size := min(len(rest[handle]), 1+random.IntN(14))
			procs[handle].buffer.Append("stdout", []byte(rest[handle][:size]))
			reg.Output.publishStream(t.Context(), procs[handle], "stdout", 0)
			rest[handle] = rest[handle][size:]
			if rest[handle] == "" {
				endOutput(reg, procs[handle])
			}
			if random.IntN(3) > 0 {
				reader.read(t)
			}
		}
		reader.read(t)
		for _, handle := range handles {
			text := reader.text[handle]
			if reader.end[handle] != int64(len(source[handle])) {
				t.Fatalf("seed %d %s: read to %d of %d", seed, handle, reader.end[handle], len(source[handle]))
			}
			if !utf8.ValidString(text) || strings.Contains(text, projectionSecret[:begunFixtureBytes]) {
				t.Fatalf("seed %d %s: delivered %q from %q", seed, handle, text, source[handle])
			}
			if reader.lost[handle] > 0 {
				continue
			}
			at := 0
			for part := range strings.SplitSeq(source[handle], projectionSecret) {
				found := strings.Index(text[at:], part)
				if found < 0 {
					t.Fatalf("seed %d %s: %q is missing from %q", seed, handle, part, text)
				}
				at += found + len(part)
			}
		}
	}
}

// Complete rows before a begun protected value are delivered at once, the held
// row is named exactly, and the rest arrives screened after the end.
func TestCompleteRowsBeforeBegunSecretAreDeliveredAtOnce(t *testing.T) {
	reg := outputRegistry(t, DefaultRingBufferBytes, nil)
	proc := outputProcess(t, reg, "a")

	const firstRow = "first complete row\n"
	const secondRow = "second complete row\n"
	for _, written := range []string{firstRow, secondRow, projectionSecret[:begunFixtureBytes]} {
		proc.buffer.Append("stdout", []byte(written))
	}
	reg.Output.publishStream(t.Context(), proc, "stdout", 0)

	got, err := allRows(t.Context(), reg)
	if err != nil {
		t.Fatalf("read rows before end: %v", err)
	}
	got = got.ByNumber()
	if len(got.Rows) != 2 || got.Rows[0].Text != firstRow || got.Rows[1].Text != secondRow {
		t.Fatalf("delivered rows before end = %+v, want %q and %q at once", got.Rows, firstRow, secondRow)
	}
	if len(got.Tasks) != 1 {
		t.Fatalf("tasks = %+v, want 1 task", got.Tasks)
	}
	task := got.Tasks[0]
	wantHeld := int64(len(firstRow + secondRow))
	if task.Held != wantHeld || task.HeldSeq == 0 || task.HeldSeq <= got.Rows[1].Seq || task.End <= task.Held {
		t.Fatalf("held bounds = %+v, want Held=%d HeldSeq>%d End>%d", task, wantHeld, got.Rows[1].Seq, wantHeld)
	}

	proc.buffer.Append("stdout", []byte(projectionSecret[begunFixtureBytes:]+"\n"))
	reg.Output.publishStream(t.Context(), proc, "stdout", 0)
	endOutput(reg, proc)

	after, err := allRows(t.Context(), reg)
	if err != nil {
		t.Fatalf("read rows after end: %v", err)
	}
	after = after.ByNumber()
	if len(after.Tasks) != 1 || !after.Tasks[0].Ended || after.Tasks[0].Held != after.Tasks[0].End || after.Tasks[0].HeldSeq != 0 {
		t.Fatalf("ended task bounds = %+v, want Held==End and HeldSeq==0", after.Tasks)
	}
	// Each write keeps its own row: the first takes the mark for the whole value,
	// the second what follows the value.
	if len(after.Rows) != 4 || after.Rows[2].Seq != task.HeldSeq || after.Rows[2].Text != "[REDACTED]" || after.Rows[3].Text != "\n" {
		t.Fatalf("rows after end = %+v, want the screened held row at seq %d and the end of its line", after.Rows, task.HeldSeq)
	}
}

// What a job writes while a read is under way belongs to the next read, for
// every task alike, and is neither delivered nor called held back.
func TestOutputWrittenDuringAReadBelongsToTheNext(t *testing.T) {
	reg := newTestRegistry(t, Config{RingBufferBytes: DefaultRingBufferBytes}, Hooks{})
	var during func()
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		if write := during; write != nil {
			during = nil
			write()
		}
		return []secretmatch.HarvestedValue{{
			Secret: projectionSecret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true,
		}}
	})
	reg.Output.SetCaptureProjector(captureprojection.New(matcher, nil))
	procs := []*Process{outputProcess(t, reg, "a"), outputProcess(t, reg, "b"), outputProcess(t, reg, "c")}
	for _, proc := range procs[:2] {
		proc.buffer.Append("stdout", []byte("before\n"))
	}
	during = func() {
		for _, proc := range procs {
			proc.buffer.Append("stdout", []byte("during\n"))
		}
	}
	for read, want := range []struct {
		rows int
		end  []int64
	}{{2, []int64{7, 7, 0}}, {5, []int64{14, 14, 7}}} {
		got, err := allRows(t.Context(), reg)
		if err != nil {
			t.Fatalf("read rows: %v", err)
		}
		for _, view := range []OutputRows{got, got.ByNumber()} {
			if len(view.Rows) != want.rows {
				t.Fatalf("read %d: rows = %+v, want %d", read, view.Rows, want.rows)
			}
			for i, task := range view.Tasks {
				if task.End != want.end[i] || task.Held != task.End || task.HeldSeq != 0 {
					t.Fatalf("read %d: task %+v, want it whole to %d", read, task, want.end[i])
				}
			}
		}
	}
	if during != nil {
		t.Fatal("nothing was written during the read")
	}
}

// However many writes land before the first is screened, eviction never leaves
// the end of a protected value behind.
func TestEvictionWaitsForScreening(t *testing.T) {
	for seed := range uint64(300) {
		random := rand.New(rand.NewPCG(seed, 35))
		reg := outputRegistry(t, 32, nil)
		proc := outputProcess(t, reg, "a")
		for range 6 {
			unscreened := 0
			write := func(stream, text string) {
				proc.buffer.Append(stream, []byte(text))
				unscreened++
			}
			screen := func() {
				for ; unscreened > 0; unscreened-- {
					reg.Output.publishStream(t.Context(), proc, "stdout", 0)
				}
			}
			write("stdout", strings.Repeat("x", 1+random.IntN(24))+" ")
			screen()
			cut := 1 + random.IntN(len(projectionSecret)-1)
			write("stdout", projectionSecret[:cut])
			screen()
			write("stdout", projectionSecret[cut:]+" ")
			for range random.IntN(4) {
				write("stderr", strings.Repeat("y", 1+random.IntN(24))+"\n")
			}
			screen()
			got, err := allRows(t.Context(), reg)
			if err != nil {
				t.Fatalf("read rows: %v", err)
			}
			for _, row := range got.Rows {
				for at := range len(projectionSecret) - begunFixtureBytes + 1 {
					if strings.Contains(row.Text, projectionSecret[at:at+begunFixtureBytes]) {
						t.Fatalf("seed %d cut %d: part of a protected value survives in %q", seed, cut, row.Text)
					}
				}
			}
		}
	}
}

// begunFixtureBytes is how much of the fixture value identifies it.
const begunFixtureBytes = 8

// A job that starts while a read is under way is in that read or in the next.
func TestOutputRowsMissNoJobThatStartsDuringARead(t *testing.T) {
	reg := outputRegistry(t, DefaultRingBufferBytes, nil)
	reader := newOutputReader(reg)
	const jobs = 300
	started := make(chan struct{})
	go func() {
		defer close(started)
		for i := range jobs {
			proc := outputProcess(t, reg, strconv.Itoa(i))
			proc.buffer.Append("stdout", []byte("up"))
			endOutput(reg, proc)
		}
	}()
	for running := true; running; {
		select {
		case <-started:
			running = false
		default:
		}
		reader.read(t)
	}
	for i := range jobs {
		if got := reader.text[strconv.Itoa(i)]; got != "up" {
			t.Fatalf("job %d: delivered %q", i, got)
		}
	}
}

func TestOutputRowsMissNothingWhileJobsWrite(t *testing.T) {
	reg := outputRegistry(t, DefaultRingBufferBytes, nil)
	reader := newOutputReader(reg)
	const writes = 200
	var writers sync.WaitGroup
	for _, handle := range []string{"a", "b", "c"} {
		proc := outputProcess(t, reg, handle)
		writers.Go(func() {
			for range writes {
				proc.buffer.Append("stdout", []byte(handle))
			}
			endOutput(reg, proc)
		})
	}
	finished := make(chan struct{})
	go func() { writers.Wait(); close(finished) }()
	for running := true; running; {
		select {
		case <-finished:
			running = false
		default:
		}
		reader.read(t)
	}
	for _, handle := range []string{"a", "b", "c"} {
		if reader.text[handle] != strings.Repeat(handle, writes) {
			t.Fatalf("%s: delivered %d of %d writes", handle, len(reader.text[handle]), writes)
		}
	}
}

// Over generated writes, host text, eviction and time, a live job's last write
// is the program's, whatever the buffer still retains.
func TestLastWriteFollowsTheProgram(t *testing.T) {
	for seed := range uint64(200) {
		random := rand.New(rand.NewPCG(seed, 32))
		now := time.Duration(0)
		reg := outputRegistry(t, 16, func() time.Duration { return now })
		proc := outputProcess(t, reg, "a")
		var want *time.Duration
		for range 40 {
			switch random.IntN(4) {
			case 0:
				now += time.Duration(1+random.IntN(5)) * time.Second
			case 1:
				proc.buffer.AppendWithOrigin("stderr", []byte("host line\n"), true)
			case 2, 3:
				proc.buffer.Append("stdout", []byte("program line\n"))
				at := now
				want = &at
			}
			reg.Output.publishStream(t.Context(), proc, "stdout", 0)
			live := reg.liveRuns()["s1"]
			got := live["a"].LastWrite
			if (got == nil) != (want == nil) || got != nil && *got != *want {
				t.Fatalf("seed %d: last write = %v, want %v", seed, got, want)
			}
		}
	}
}

func TestOutputRowsRefuseOutputThatCannotBeScreened(t *testing.T) {
	reg := outputRegistry(t, DefaultRingBufferBytes, nil)
	proc := outputProcess(t, reg, "a")
	proc.buffer.Append("stdout", []byte("text"))
	reg.Output.SetCaptureProjector(nil)
	if rows, err := allRows(context.WithoutCancel(t.Context()), reg); err == nil {
		t.Fatalf("read unscreened rows: %+v", rows)
	}
}
