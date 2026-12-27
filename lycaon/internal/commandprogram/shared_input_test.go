package commandprogram

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"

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
