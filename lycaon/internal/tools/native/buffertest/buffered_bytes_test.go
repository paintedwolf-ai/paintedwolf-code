package buffertest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/policycode"
)

func TestBufferedBytesAdmitsCapacityBeforeGrowthAndReleases(t *testing.T) {
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 10, State: 4096})
	testutil.FailErr(t, "toolcontract.NewProgramMemory failed", err)
	revisions := native.ExecutionRevisions{Memory: memory}
	buffer, err := revisions.NewBufferedBytes(t.Context(), 4096, "whole_file_bytes")
	testutil.FailErr(t, "revisions.NewBufferedBytes failed", err)
	if _, err = buffer.Write(bytes.Repeat([]byte{'a'}, 4096)); err != nil {
		testutil.FailErr(t, "buffer.Write failed", err)
	}
	if _, err = buffer.Write([]byte{'b'}); err == nil || len(buffer.Bytes) != 4096 {
		t.Fatalf("overflow changed body: %v bytes %d", err, len(buffer.Bytes))
	}
	buffer.Close()
	if memory.InUse() != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("buffer reservations remain %+v", memory.InUse())
	}
}

func TestBufferedBytesRefusesGrowthWithoutLosingPriorBody(t *testing.T) {
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 10, State: 96 << 10})
	testutil.FailErr(t, "toolcontract.NewProgramMemory failed", err)
	buffer, err := (native.ExecutionRevisions{Memory: memory}).NewBufferedBytes(t.Context(), 128<<10, "whole_file_bytes")
	testutil.FailErr(t, "allocate buffered bytes", err)
	original := bytes.Repeat([]byte{'x'}, 64<<10)
	if _, err = buffer.Write(original); err != nil {
		testutil.FailErr(t, "buffer.Write failed", err)
	}
	_, err = buffer.Write([]byte{'y'})
	var limit *toolcontract.ProgramMemoryLimitError
	if !errors.As(err, &limit) || !bytes.Equal(buffer.Bytes, original) || memory.InUse().State != 64<<10 {
		t.Fatalf("growth refusal %v held %+v body %d", err, memory.InUse(), len(buffer.Bytes))
	}
	buffer.Close()
	if memory.InUse() != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("growth leak %+v", memory.InUse())
	}
}

func TestBufferedBytesResetReusesOnlyAdmittedCapacity(t *testing.T) {
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 4096})
	testutil.FailErr(t, "toolcontract.NewProgramMemory failed", err)
	buffer, err := (native.ExecutionRevisions{Memory: memory}).NewBufferedBytes(t.Context(), 4096, "record_bytes")
	testutil.FailErr(t, "allocate buffered bytes", err)
	for range 100 {
		if err := buffer.Reset(); err != nil {
			testutil.FailErr(t, "buffer.Reset failed", err)
		}
		if _, err := buffer.Write([]byte("new record")); err != nil {
			testutil.FailErr(t, "buffer.Write failed", err)
		}
		if string(buffer.Bytes) != "new record" || memory.InUse().State != 4096 {
			t.Fatalf("record %q memory %+v", buffer.Bytes, memory.InUse())
		}
	}
	buffer.Close()
	if !errors.Is(buffer.Reset(), io.ErrClosedPipe) || memory.InUse() != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("closed buffer retains memory %+v", memory.InUse())
	}
}

func TestBufferedBytesExactLimitAndOverflow(t *testing.T) {
	t.Parallel()
	var rev native.ExecutionRevisions
	buf, err := rev.NewBufferedBytes(context.Background(), 12, "test_limit")
	testutil.FailErr(t, "NewBufferedBytes", err)
	defer buf.Close()

	n, err := buf.Write([]byte("12345678"))
	testutil.FailErr(t, "first write", err)
	if n != 8 {
		t.Fatalf("wrote %d, want 8", n)
	}
	n, err = buf.Write([]byte("9012"))
	testutil.FailErr(t, "fill to limit", err)
	if n != 4 {
		t.Fatalf("wrote %d, want 4", n)
	}
	if string(buf.Bytes) != "123456789012" {
		t.Fatalf("Bytes = %q, want 123456789012", string(buf.Bytes))
	}
	if _, err := buf.Write([]byte("x")); err == nil {
		t.Fatal("expected error writing one byte past limit")
	} else if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.CommandLimitExceeded {
		t.Fatalf("err = %v, want COMMAND_LIMIT_EXCEEDED", err)
	}
}
