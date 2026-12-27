package commandprogram

import (
	"context"
	"errors"
	"io"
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

	_, err = pipe.Write([]byte("line1\nline2\n"))
	testutil.FailErr(t, "write pipe", err)
	testutil.FailErr(t, "record mapping", pipe.RecordSourceMapping(candidateMappingFixture()))
	testutil.FailErr(t, "close producer", pipe.CloseProducer(nil))

	if !in.InputReady() {
		t.Fatal("non-empty pipe reported InputReady() = false")
	}
	buf := make([]byte, 6)
	_, err = io.ReadFull(in, buf)
	testutil.FailErr(t, "read line1 before materialize", err)
	if string(buf) != "line1\n" {
		t.Fatalf("read %q, want %q", string(buf), "line1\n")
	}
	mappings, err := in.SettledSourceMappings(t.Context())
	testutil.FailErr(t, "settled mappings before materialize", err)
	if len(mappings) != 1 || mappings[0].Source != candidateMappingFixture().Source {
		t.Fatalf("mappings before materialize = %+v", mappings)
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
	mappings, err = in.SettledSourceMappings(t.Context())
	testutil.FailErr(t, "settled mappings after materialize", err)
	if len(mappings) != 0 {
		t.Fatalf("mappings after materialize = %+v, want none", mappings)
	}

	rest, err := io.ReadAll(in)
	testutil.FailErr(t, "read remaining after materialize", err)
	if string(rest) != "line2\n" {
		t.Fatalf("remaining = %q, want %q", string(rest), "line2\n")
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
	if _, err := in.MaterializeOSFile(); !errors.Is(err, io.ErrClosedPipe) && err == nil {
		t.Fatalf("MaterializeOSFile after close = %v, want error", err)
	}
	if !pipe.ConsumerClosed() {
		t.Fatal("closeScope did not close underlying pipe consumer")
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
