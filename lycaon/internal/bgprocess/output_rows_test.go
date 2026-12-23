package bgprocess

import (
	"context"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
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
	proc.buffer.Flush()
	reg.jobs.mu.Lock()
	proc.running, proc.hasExit, proc.ended = false, true, true
	reg.jobs.mu.Unlock()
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
	got, err := r.reg.Output.Rows(t.Context(), "s1")
	if err != nil {
		t.Fatalf("read rows: %v", err)
	}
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
			got, err := reg.Output.Rows(t.Context(), "s1")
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

// Over generated writes, host text, eviction and time, activity dates the last
// program write, and an armed reader hears only the first write it had not seen.
func TestOutputActivityFollowsTheProgram(t *testing.T) {
	for seed := range uint64(200) {
		random := rand.New(rand.NewPCG(seed, 32))
		now := time.Duration(0)
		reg := outputRegistry(t, 16, func() time.Duration { return now })
		proc := outputProcess(t, reg, "a")
		var want OutputActivity
		notified, expected, armed := 0, 0, false
		for range 40 {
			switch random.IntN(5) {
			case 0:
				now += time.Duration(1+random.IntN(5)) * time.Second
			case 1:
				proc.buffer.AppendWithOrigin("stderr", []byte("host line\n"), true)
			case 2, 3:
				proc.buffer.Append("stdout", []byte("program line\n"))
				want = OutputActivity{Writes: want.Writes + 1, LastAt: now}
				if armed {
					expected, armed = expected+1, false
				}
			case 4:
				if armed {
					continue
				}
				stale := OutputActivity{Writes: want.Writes + 1, LastAt: now}
				if _, took, err := reg.Output.OnNextWrite("s1", "a", stale, func() { notified += 1000 }); err != nil || took {
					t.Fatalf("seed %d: armed on activity the job never had: %v %v", seed, took, err)
				}
				seen, err := reg.Output.OutputActivity("s1", "a")
				if err != nil {
					t.Fatalf("read activity: %v", err)
				}
				cancel, took, err := reg.Output.OnNextWrite("s1", "a", seen, func() { notified++ })
				if err != nil || !took {
					t.Fatalf("seed %d: arm next write: %v %v", seed, took, err)
				}
				if armed = random.IntN(3) > 0; !armed {
					cancel()
				}
			}
			reg.Output.publishStream(t.Context(), proc, "stdout", 0)
			got, err := reg.Output.OutputActivity("s1", "a")
			if err != nil || got != want {
				t.Fatalf("seed %d: activity = %+v (%v), want %+v", seed, got, err, want)
			}
			if notified != expected {
				t.Fatalf("seed %d: heard %d writes, want %d", seed, notified, expected)
			}
			runs, _ := reg.LiveRuns("s1")
			live := runs["a"].LastWrite
			if (live != nil) != (want.Writes > 0) || live != nil && *live != want.LastAt {
				t.Fatalf("seed %d: live last write = %v, want %+v", seed, live, want)
			}
		}
	}
}

func TestOutputRowsRefuseOutputThatCannotBeScreened(t *testing.T) {
	reg := outputRegistry(t, DefaultRingBufferBytes, nil)
	proc := outputProcess(t, reg, "a")
	proc.buffer.Append("stdout", []byte("text"))
	reg.Output.SetCaptureProjector(nil)
	if rows, err := reg.Output.Rows(context.WithoutCancel(t.Context()), "s1"); err == nil {
		t.Fatalf("read unscreened rows: %+v", rows)
	}
}
