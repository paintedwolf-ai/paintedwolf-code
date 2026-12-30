package commandprogram

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSharedInputPreservesMappingsBeforeAndDropsAfterMaterialize(t *testing.T) {
	budget, err := NewByteBudget("stream_bytes", 1<<20)
	testutil.FailErr(t, "create budget", err)
	pipe, err := NewBytePipe(t.Context(), budget, mappingMemory(t, 1<<20))
	testutil.FailErr(t, "create pipe", err)
	in := newSharedInput(pipe.ConsumerEnd(), pipe.CloseConsumer)
	defer func() { _ = in.closeScope() }()

	if _, isCloser := any(in).(io.Closer); isCloser {
		t.Fatal("sharedInput must not expose io.Closer")
	}
	if in.PipeIdentity() != pipe.PipeIdentity() {
		t.Fatalf("PipeIdentity() = %v, want %v", in.PipeIdentity(), pipe.PipeIdentity())
	}
	if in.InputReady() {
		t.Fatal("empty pipe reported InputReady() = true")
	}

	written := make(chan error, 1)
	go func() {
		_, werr := pipe.Write([]byte("line1\nline2\n"))
		if werr == nil {
			werr = pipe.RecordSourceMapping(candidateMappingFixture())
		}
		if werr == nil {
			werr = pipe.CloseProducer(nil)
		}
		written <- werr
	}()

	buf := make([]byte, 6)
	_, err = io.ReadFull(in, buf)
	testutil.FailErr(t, "read line1 before materialize", err)
	if string(buf) != "line1\n" {
		t.Fatalf("read %q, want %q", string(buf), "line1\n")
	}
	if !in.InputReady() {
		t.Fatal("buffered pipe reported InputReady() = false")
	}

	// Materializing switches the scope input to an OS pipe and clears mappings/identity.
	f1, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize first", err)
	f2, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize second", err)
	if f1 != f2 {
		t.Fatal("second MaterializeOSFile returned a different file")
	}
	if in.PipeIdentity() != nil {
		t.Fatalf("PipeIdentity() after materialize = %v, want nil", in.PipeIdentity())
	}
	mappings, err := in.SettledSourceMappings(t.Context())
	testutil.FailErr(t, "settled mappings after materialize", err)
	if len(mappings) != 0 {
		t.Fatalf("mappings after materialize = %+v, want none", mappings)
	}

	rest, err := io.ReadAll(in)
	testutil.FailErr(t, "read remaining after materialize", err)
	if string(rest) != "line2\n" {
		t.Fatalf("remaining = %q, want %q", string(rest), "line2\n")
	}
	testutil.FailErr(t, "producer write", <-written)
}

func TestSharedInputMappingsVisibleBeforeMaterialize(t *testing.T) {
	budget, err := NewByteBudget("stream_bytes", 1<<20)
	testutil.FailErr(t, "create budget", err)
	pipe, err := NewBytePipe(t.Context(), budget, mappingMemory(t, 1<<20))
	testutil.FailErr(t, "create pipe", err)
	in := newSharedInput(pipe.ConsumerEnd(), pipe.CloseConsumer)
	defer func() { _ = in.closeScope() }()

	written := make(chan error, 1)
	payload := strings.Repeat("x", 30)
	go func() {
		_, werr := pipe.Write([]byte(payload))
		if werr == nil {
			werr = pipe.RecordSourceMapping(candidateMappingFixture())
		}
		if werr == nil {
			werr = pipe.CloseProducer(nil)
		}
		written <- werr
	}()

	data, err := io.ReadAll(in)
	testutil.FailErr(t, "read all before materialize", err)
	if string(data) != payload {
		t.Fatalf("data = %q, want %q", string(data), payload)
	}
	testutil.FailErr(t, "producer write", <-written)
	mappings, err := in.SettledSourceMappings(t.Context())
	testutil.FailErr(t, "settled mappings before materialize", err)
	if len(mappings) != 1 || mappings[0].Source != candidateMappingFixture().Source {
		t.Fatalf("mappings before materialize = %+v", mappings)
	}
}

func TestSharedInputReadContextCancelAndSilentProducerClose(t *testing.T) {
	budget, err := NewByteBudget("stream_bytes", 1<<20)
	testutil.FailErr(t, "create budget", err)
	pipe, err := NewBytePipe(t.Context(), budget, nil)
	testutil.FailErr(t, "create pipe", err)
	in := newSharedInput(pipe.ConsumerEnd(), pipe.CloseConsumer)

	_, err = in.MaterializeOSFile()
	testutil.FailErr(t, "materialize silent pipe", err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var b [1]byte
	if _, err := in.ReadContext(ctx, b[:]); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadContext on canceled ctx = %v, want context.Canceled", err)
	}

	// Closing the scope must return promptly without waiting for the silent producer.
	testutil.FailErr(t, "closeScope", in.closeScope())
	testutil.FailErr(t, "closeScope idempotent", in.closeScope())
	if _, err := in.MaterializeOSFile(); err == nil {
		t.Fatal("MaterializeOSFile after close succeeded, want error")
	}
	if !pipe.ConsumerClosed() {
		t.Fatal("closeScope did not close underlying pipe consumer")
	}
}

type observedCancelContext struct {
	context.Context
	mu         sync.Mutex
	calls      int
	registered chan struct{}
}

func (c *observedCancelContext) Done() <-chan struct{} {
	c.mu.Lock()
	c.calls++
	if c.calls == 2 {
		close(c.registered)
	}
	c.mu.Unlock()
	return c.Context.Done()
}

func TestSharedInputCancelBlockedReadAfterExternalInheritance(t *testing.T) {
	budget, err := NewByteBudget("stream_bytes", 1<<20)
	testutil.FailErr(t, "create budget", err)
	pipe, err := NewBytePipe(t.Context(), budget, nil)
	testutil.FailErr(t, "create pipe", err)
	in := newSharedInput(pipe.ConsumerEnd(), pipe.CloseConsumer)
	defer func() { _ = in.closeScope() }()

	releaseSecond := make(chan struct{})
	producerDone := make(chan error, 1)
	go func() {
		if _, werr := pipe.Write([]byte("first\n")); werr != nil {
			producerDone <- werr
			return
		}
		<-releaseSecond
		if _, werr := pipe.Write([]byte("second\n")); werr != nil {
			producerDone <- werr
			return
		}
		producerDone <- pipe.CloseProducer(nil)
	}()

	// Step 1: an actual external process inherits the shared *os.File stdin
	// (on Unix, os/exec calls f.Fd() and switches the pipe to blocking mode).
	f, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize os file", err)
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "exit 0")
	cmd.Stdin = f
	testutil.FailErr(t, "run external command with inherited stdin", cmd.Run())

	// Step 2: a native reader consumes the first batch from the same input.
	first := make([]byte, len("first\n"))
	_, err = io.ReadFull(in, first)
	testutil.FailErr(t, "read first batch", err)
	if string(first) != "first\n" {
		t.Fatalf("first batch = %q, want %q", string(first), "first\n")
	}

	// Step 3: a second native ReadContext blocks while the producer is silent;
	// synchronize on actual cancellation registration in waitFDReadable, then
	// cancel only that read's context without closing the source or losing bytes.
	baseCtx, cancelRead := context.WithCancel(t.Context())
	defer cancelRead()
	readCtx := &observedCancelContext{Context: baseCtx, registered: make(chan struct{})}
	readErrCh := make(chan error, 1)
	go func() {
		var b [1]byte
		_, rerr := in.ReadContext(readCtx, b[:])
		readErrCh <- rerr
	}()

	<-readCtx.registered
	cancelRead()

	if rerr := <-readErrCh; !errors.Is(rerr, context.Canceled) {
		t.Fatalf("blocked ReadContext after external inheritance = %v, want context.Canceled", rerr)
	}

	// Step 4: the source is still open and subsequent bytes arrive intact.
	close(releaseSecond)
	rest, err := io.ReadAll(in)
	testutil.FailErr(t, "read remaining bytes after canceled read", err)
	if string(rest) != "second\n" {
		t.Fatalf("remaining bytes = %q, want %q", string(rest), "second\n")
	}
	testutil.FailErr(t, "producer completion", <-producerDone)
}

func TestSharedInputReadinessAfterExternalInheritance(t *testing.T) {
	budget, err := NewByteBudget("stream_bytes", 1<<20)
	testutil.FailErr(t, "create budget", err)
	pipe, err := NewBytePipe(t.Context(), budget, nil)
	testutil.FailErr(t, "create pipe", err)
	in := newSharedInput(pipe.ConsumerEnd(), pipe.CloseConsumer)
	defer func() { _ = in.closeScope() }()

	allowWrite := make(chan struct{})
	wroteBytes := make(chan struct{})
	allowClose := make(chan struct{})
	producerDone := make(chan error, 1)
	go func() {
		<-allowWrite
		if _, werr := pipe.Write([]byte("xy")); werr != nil {
			producerDone <- werr
			return
		}
		close(wroteBytes)
		<-allowClose
		producerDone <- pipe.CloseProducer(nil)
	}()

	f, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize os file", err)
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "exit 0")
	cmd.Stdin = f
	testutil.FailErr(t, "run external command", cmd.Run())

	// 1. Silent open producer: not ready.
	if in.InputReady() {
		t.Fatal("silent open producer reported InputReady() = true")
	}

	// 2. Bytes buffered in the OS pipe: ready without consuming any bytes.
	close(allowWrite)
	<-wroteBytes
	testutil.WaitFor(t, "OS pipe becomes readable after write", in.InputReady)
	var got [2]byte
	_, err = io.ReadFull(in, got[:])
	testutil.FailErr(t, "read buffered bytes intact", err)
	if string(got[:]) != "xy" {
		t.Fatalf("read %q, want %q", string(got[:]), "xy")
	}
	if in.InputReady() {
		t.Fatal("drained open pipe reported InputReady() = true")
	}

	// 3. Closed producer (EOF): ready (matching pipeConsumer).
	close(allowClose)
	testutil.FailErr(t, "producer close", <-producerDone)
	testutil.WaitFor(t, "OS pipe reports ready at EOF", in.InputReady)
	var b [1]byte
	if n, rerr := in.Read(b[:]); n != 0 || !errors.Is(rerr, io.EOF) {
		t.Fatalf("read at EOF = (%d, %v), want (0, io.EOF)", n, rerr)
	}
}

type failingSourceReader struct {
	prefix *strings.Reader
	err    error
}

func (r *failingSourceReader) Read(p []byte) (int, error) {
	if r.prefix.Len() > 0 {
		return r.prefix.Read(p)
	}
	return 0, r.err
}

func TestSharedInputPropagatesNonEOFSourceErrorAfterMaterialize(t *testing.T) {
	boom := errors.New("disk read failed")
	in := newSharedInput(&failingSourceReader{prefix: strings.NewReader("ok\n"), err: boom}, nil)
	defer func() { _ = in.closeScope() }()

	f, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize failing source", err)
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "exit 0")
	cmd.Stdin = f
	testutil.FailErr(t, "run external command", cmd.Run())

	data, err := io.ReadAll(in)
	if string(data) != "ok\n" {
		t.Fatalf("prefix bytes = %q, want %q", string(data), "ok\n")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}

func TestSharedInputWithActivityAndNonMappedSource(t *testing.T) {
	in := newSharedInput(strings.NewReader("abc"), nil)
	defer func() { _ = in.closeScope() }()
	streams := (Streams{Input: in}).WithActivity(&ExecutionWait{})
	if streams.Reader(0) == nil {
		t.Fatal("WithActivity cleared reader")
	}
	act, ok := streams.Input.(activitySharedInput)
	if !ok {
		t.Fatalf("WithActivity reader type = %T, want activitySharedInput", streams.Input)
	}
	if !act.InputReady() {
		t.Fatal("strings.Reader should report InputReady() = true")
	}
	if mappings, err := act.SettledSourceMappings(t.Context()); err != nil || len(mappings) != 0 {
		t.Fatalf("non-mapped source mappings = %+v, %v", mappings, err)
	}
	if act.PipeIdentity() != nil {
		t.Fatalf("non-pipe identity = %v, want nil", act.PipeIdentity())
	}
	var first [1]byte
	n, err := act.ReadContext(t.Context(), first[:])
	testutil.FailErr(t, "ReadContext via activitySharedInput", err)
	if n != 1 || first[0] != 'a' {
		t.Fatalf("first = %q, want 'a'", first[:n])
	}
	f, err := act.MaterializeOSFile()
	testutil.FailErr(t, "MaterializeOSFile via activitySharedInput", err)
	if f == nil {
		t.Fatal("MaterializeOSFile returned nil")
	}
	data, err := io.ReadAll(act)
	testutil.FailErr(t, "read via activitySharedInput", err)
	if string(data) != "bc" {
		t.Fatalf("data = %q, want %q", string(data), "bc")
	}
}

type guardedCloseSource struct {
	data                   []byte
	offset                 int
	readEntered            chan struct{}
	enterOnce              sync.Once
	releaseRead            chan struct{}
	inRead                 atomic.Int32
	closed                 atomic.Bool
	closeCount             atomic.Int32
	readDuringOrAfterClose atomic.Bool
}

func (g *guardedCloseSource) Read(p []byte) (int, error) {
	if g.closed.Load() {
		g.readDuringOrAfterClose.Store(true)
	}
	g.inRead.Add(1)
	defer g.inRead.Add(-1)
	if g.readEntered != nil {
		g.enterOnce.Do(func() { close(g.readEntered) })
	}
	if g.releaseRead != nil {
		<-g.releaseRead
	}
	if g.closed.Load() {
		g.readDuringOrAfterClose.Store(true)
	}
	if g.offset >= len(g.data) {
		return 0, io.EOF
	}
	n := copy(p, g.data[g.offset:])
	g.offset += n
	return n, nil
}

func (g *guardedCloseSource) Close() error {
	if g.inRead.Load() > 0 {
		g.readDuringOrAfterClose.Store(true)
	}
	g.closed.Store(true)
	g.closeCount.Add(1)
	g.data = nil
	return nil
}

type guardedSilentContextSource struct {
	readEntered            chan struct{}
	enterOnce              sync.Once
	never                  chan struct{}
	inRead                 atomic.Int32
	closed                 atomic.Bool
	closeCount             atomic.Int32
	readDuringOrAfterClose atomic.Bool
	state                  int
}

func (g *guardedSilentContextSource) Read(p []byte) (int, error) {
	return g.ReadContext(context.Background(), p)
}

func (g *guardedSilentContextSource) ReadContext(ctx context.Context, _ []byte) (int, error) {
	if g.closed.Load() {
		g.readDuringOrAfterClose.Store(true)
	}
	g.inRead.Add(1)
	defer g.inRead.Add(-1)
	if g.readEntered != nil {
		g.enterOnce.Do(func() { close(g.readEntered) })
	}
	select {
	case <-ctx.Done():
		_ = g.state
		if g.closed.Load() {
			g.readDuringOrAfterClose.Store(true)
		}
		return 0, ctx.Err()
	case <-g.never:
		return 0, io.EOF
	}
}

func (g *guardedSilentContextSource) Close() error {
	if g.inRead.Load() > 0 {
		g.readDuringOrAfterClose.Store(true)
	}
	g.closed.Store(true)
	g.closeCount.Add(1)
	g.state = 1
	return nil
}

func TestSharedInputClosesSourceOnlyAfterAllReadsFinish(t *testing.T) {
	t.Run("early_end", func(t *testing.T) {
		src := &guardedCloseSource{
			data:        []byte("payload\n"),
			readEntered: make(chan struct{}),
			releaseRead: make(chan struct{}),
		}
		in := newSharedInput(src, src.Close)
		_, err := in.MaterializeOSFile()
		testutil.FailErr(t, "materialize", err)
		<-src.readEntered

		closeDone := make(chan error, 1)
		go func() { closeDone <- in.closeScope() }()
		<-in.scopeCtx.Done()

		if src.closed.Load() {
			close(src.releaseRead)
			<-closeDone
			t.Fatal("closeScope closed source while copier was still inside Read")
		}
		close(src.releaseRead)
		testutil.FailErr(t, "closeScope", <-closeDone)
		<-in.copierDone

		if !src.closed.Load() || src.closeCount.Load() != 1 {
			t.Fatalf("close state = (%v, %d), want (true, 1)", src.closed.Load(), src.closeCount.Load())
		}
		if src.readDuringOrAfterClose.Load() {
			t.Fatal("detected read during or after source Close")
		}
	})

	t.Run("silent_producer", func(t *testing.T) {
		src := &guardedSilentContextSource{
			readEntered: make(chan struct{}),
			never:       make(chan struct{}),
		}
		in := newSharedInput(src, src.Close)
		_, err := in.MaterializeOSFile()
		testutil.FailErr(t, "materialize silent context source", err)
		<-src.readEntered

		testutil.FailErr(t, "closeScope on silent producer", in.closeScope())
		if !src.closed.Load() || src.closeCount.Load() != 1 {
			t.Fatalf("close state = (%v, %d), want (true, 1)", src.closed.Load(), src.closeCount.Load())
		}
		if src.readDuringOrAfterClose.Load() {
			t.Fatal("detected read during or after source Close on silent producer")
		}

		// A producer blocked on a BytePipe still learns immediately that its reader left.
		budget, err := NewByteBudget("stream_bytes", 1<<20)
		testutil.FailErr(t, "create budget", err)
		pipe, err := NewBytePipe(t.Context(), budget, nil)
		testutil.FailErr(t, "create pipe", err)
		pipeIn := newSharedInput(pipe.ConsumerEnd(), pipe.CloseConsumer)
		_, err = pipeIn.MaterializeOSFile()
		testutil.FailErr(t, "materialize pipe", err)

		writeErr := make(chan error, 1)
		go func() {
			_, werr := pipe.Write([]byte("blocked-write"))
			writeErr <- werr
		}()
		testutil.FailErr(t, "closeScope on pipe", pipeIn.closeScope())
		if !pipe.ConsumerClosed() {
			t.Fatal("closeScope did not close underlying BytePipe consumer")
		}
		if werr := <-writeErr; werr != nil && !errors.Is(werr, ErrConsumerClosed) && !errors.Is(werr, io.ErrClosedPipe) {
			t.Fatalf("blocked pipe write err = %v, want consumer closed", werr)
		}
	})

	t.Run("full_read", func(t *testing.T) {
		src := &guardedCloseSource{data: []byte("complete\n")}
		in := newSharedInput(src, src.Close)
		_, err := in.MaterializeOSFile()
		testutil.FailErr(t, "materialize full read", err)

		data, err := io.ReadAll(in)
		testutil.FailErr(t, "read all", err)
		if string(data) != "complete\n" {
			t.Fatalf("data = %q, want %q", string(data), "complete\n")
		}
		testutil.FailErr(t, "closeScope", in.closeScope())
		if !src.closed.Load() || src.closeCount.Load() != 1 {
			t.Fatalf("close state = (%v, %d), want (true, 1)", src.closed.Load(), src.closeCount.Load())
		}
		if src.readDuringOrAfterClose.Load() {
			t.Fatal("detected read during or after source Close on full read")
		}
	})

	t.Run("native_read_during_close", func(t *testing.T) {
		src := &guardedCloseSource{
			data:        []byte("native\n"),
			readEntered: make(chan struct{}),
			releaseRead: make(chan struct{}),
		}
		in := newSharedInput(src, src.Close)

		readDone := make(chan error, 1)
		go func() {
			var b [16]byte
			_, rerr := in.Read(b[:])
			readDone <- rerr
		}()
		<-src.readEntered

		testutil.FailErr(t, "closeScope during native read", in.closeScope())
		if src.closed.Load() {
			close(src.releaseRead)
			<-readDone
			t.Fatal("closeScope closed source while native Read was still inside source")
		}
		close(src.releaseRead)
		testutil.FailErr(t, "native read completion", <-readDone)

		if !src.closed.Load() || src.closeCount.Load() != 1 {
			t.Fatalf("close state = (%v, %d), want (true, 1)", src.closed.Load(), src.closeCount.Load())
		}
		if src.readDuringOrAfterClose.Load() {
			t.Fatal("detected read during or after source Close on native read")
		}
		if !in.InputReady() {
			t.Fatal("closed sharedInput reported InputReady() = false, want true")
		}
	})
}

func TestSharedInputCloseScopeDoesNotHangWithSurvivingDescendant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell descendant fixture")
	}
	// Larger than both Linux and macOS OS pipe buffers so the copier blocks in writeAll.
	src := &guardedCloseSource{data: bytes.Repeat([]byte("a"), 1<<20)}
	in := newSharedInput(src, src.Close)
	f, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize large source", err)

	readyR, readyW, err := os.Pipe()
	testutil.FailErr(t, "create ready pipe", err)
	defer func() { _ = readyR.Close() }()
	holdR, holdW, err := os.Pipe()
	testutil.FailErr(t, "create hold pipe", err)
	t.Cleanup(func() { _ = holdW.Close() })

	// The parent shell duplicates stdin onto fd 5 before spawning a background
	// descendant that signals readiness on fd 3 and blocks on fd 4 until t.Cleanup closes holdW.
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `exec 5<&0; { echo ready >&3; exec 3>&-; cat <&4 >/dev/null; } &`)
	cmd.Stdin = f
	cmd.ExtraFiles = []*os.File{readyW, holdR}
	testutil.FailErr(t, "start parent shell", cmd.Start())
	_ = readyW.Close()
	_ = holdR.Close()
	testutil.FailErr(t, "wait parent shell exit", cmd.Wait())

	ready, err := io.ReadAll(readyR)
	testutil.FailErr(t, "read descendant ready signal", err)
	if strings.TrimSpace(string(ready)) != "ready" {
		t.Fatalf("descendant ready signal = %q, want ready", string(ready))
	}

	// Close the scope while the surviving descendant still holds the OS pipe read end open.
	closeDone := make(chan error, 1)
	go func() { closeDone <- in.closeScope() }()
	var closeErr error
	testutil.WaitFor(t, "closeScope returns while surviving descendant holds stdin", func() bool {
		select {
		case closeErr = <-closeDone:
			return true
		default:
			return false
		}
	})
	testutil.FailErr(t, "closeScope with surviving descendant", closeErr)
	if err := in.sourceErr(); err != nil {
		t.Fatalf("sourceErr() = %v, want nil when write ended by closeScope", err)
	}
	if !in.InputReady() {
		t.Fatal("closed sharedInput reported InputReady() = false, want true")
	}
	if !src.closed.Load() || src.closeCount.Load() != 1 {
		t.Fatalf("close state = (%v, %d), want (true, 1)", src.closed.Load(), src.closeCount.Load())
	}
	if src.readDuringOrAfterClose.Load() {
		t.Fatal("detected read during or after source Close with surviving descendant")
	}
}

type silentPlainReader struct {
	entered   chan struct{}
	enterOnce sync.Once
	release   chan struct{}
}

func (r *silentPlainReader) Read(_ []byte) (int, error) {
	r.enterOnce.Do(func() { close(r.entered) })
	<-r.release
	return 0, io.EOF
}

func TestSharedInputCloseScopeDoesNotWaitOnSilentPlainReader(t *testing.T) {
	src := &silentPlainReader{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(src.release) })

	in := newSharedInput(src, nil)
	_, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize silent plain reader", err)
	<-src.entered

	closeDone := make(chan error, 1)
	go func() { closeDone <- in.closeScope() }()

	var closeErr error
	testutil.WaitFor(t, "closeScope returns without waiting on silent plain reader", func() bool {
		select {
		case closeErr = <-closeDone:
			return true
		default:
			return false
		}
	})
	testutil.FailErr(t, "closeScope on silent plain reader", closeErr)
}

type deadlineWakeReader struct {
	entered   chan struct{}
	enterOnce sync.Once
	woken     chan struct{}
	wakeOnce  sync.Once
	closed    atomic.Bool
}

func (r *deadlineWakeReader) Read(_ []byte) (int, error) {
	r.enterOnce.Do(func() { close(r.entered) })
	<-r.woken
	return 0, os.ErrDeadlineExceeded
}

func (r *deadlineWakeReader) SetReadDeadline(_ time.Time) error {
	r.wakeOnce.Do(func() { close(r.woken) })
	return nil
}

func (r *deadlineWakeReader) Close() error {
	r.closed.Store(true)
	return nil
}

func TestSharedInputCloseScopeWakesDeadlineReader(t *testing.T) {
	src := &deadlineWakeReader{
		entered: make(chan struct{}),
		woken:   make(chan struct{}),
	}
	in := newSharedInput(src, src.Close)
	_, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize deadline reader", err)
	<-src.entered

	testutil.FailErr(t, "closeScope on deadline reader", in.closeScope())
	select {
	case <-in.copierDone:
	default:
		t.Fatal("closeScope returned before waking and joining deadline reader copier")
	}
	if !src.closed.Load() {
		t.Fatal("closeScope did not close deadline reader before returning")
	}
}

type lateDeliverPlainReader struct {
	mu        sync.Mutex
	entered   chan struct{}
	enterOnce sync.Once
	release   chan struct{}
	chunks    []string
}

func (r *lateDeliverPlainReader) Read(p []byte) (int, error) {
	r.enterOnce.Do(func() { close(r.entered) })
	<-r.release
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	chunk := r.chunks[0]
	r.chunks = r.chunks[1:]
	return copy(p, chunk), nil
}

func TestSharedInputCloseScopePreservesLateBytesFromUnwakeableReader(t *testing.T) {
	src := &lateDeliverPlainReader{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		chunks:  []string{"late-chunk\n", "next-chunk\n"},
	}
	in1 := newSharedInput(src, nil)
	_, err := in1.MaterializeOSFile()
	testutil.FailErr(t, "materialize first scope", err)
	<-src.entered

	testutil.FailErr(t, "closeScope first scope", in1.closeScope())
	close(src.release)
	<-in1.copierDone

	in2 := newSharedInput(src, nil)
	defer func() { _ = in2.closeScope() }()
	got, err := io.ReadAll(in2)
	testutil.FailErr(t, "read from second scope", err)
	if string(got) != "late-chunk\nnext-chunk\n" {
		t.Fatalf("second scope read %q, want %q", string(got), "late-chunk\nnext-chunk\n")
	}
}

type stubbornContextReader struct {
	entered   chan struct{}
	enterOnce sync.Once
	release   chan struct{}
}

func (r *stubbornContextReader) Read(p []byte) (int, error) {
	return r.ReadContext(context.Background(), p)
}

func (r *stubbornContextReader) ReadContext(_ context.Context, _ []byte) (int, error) {
	r.enterOnce.Do(func() { close(r.entered) })
	<-r.release
	return 0, io.EOF
}

func TestSharedInputCloseScopeDoesNotHangOnStubbornReadContext(t *testing.T) {
	src := &stubbornContextReader{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(src.release) })

	in := newSharedInput(src, nil)
	_, err := in.MaterializeOSFile()
	testutil.FailErr(t, "materialize stubborn context reader", err)
	<-src.entered

	closeDone := make(chan error, 1)
	go func() { closeDone <- in.closeScope() }()

	select {
	case err := <-closeDone:
		testutil.FailErr(t, "closeScope on stubborn context reader", err)
	case <-time.After(time.Second):
		t.Fatal("closeScope hung waiting on ReadContext that ignored context")
	}
}
