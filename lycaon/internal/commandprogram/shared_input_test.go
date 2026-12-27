package commandprogram

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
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
	if in.InputReady() {
		t.Fatal("materialized OS pipe reported InputReady() = true")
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
	// canceling only that read's context must interrupt it without closing the
	// source or losing subsequent bytes.
	readCtx, cancelRead := context.WithCancel(t.Context())
	defer cancelRead()
	readErrCh := make(chan error, 1)
	go func() {
		var b [1]byte
		_, rerr := in.ReadContext(readCtx, b[:])
		readErrCh <- rerr
	}()

	// Let the blocked read enter the kernel by running a quick external no-op
	// child as a synchronized barrier (no clock sleep), then cancel readCtx.
	barrier := exec.CommandContext(t.Context(), "sh", "-c", "exit 0")
	testutil.FailErr(t, "run barrier process", barrier.Run())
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
