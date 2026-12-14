package native

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestBufferedBytesAdmitsCapacityBeforeGrowthAndReleases(t *testing.T) {
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 10, State: 4096})
	testutil.FailErr(t, "toolcontract.NewProgramMemory failed", err)
	revisions := ExecutionRevisions{Memory: memory}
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

func TestExecutionSourceVerifyStreamsEncodedIdentityAndRefusesFalseTextPin(t *testing.T) {
	for _, encoding := range []string{textfile.UTF8, textfile.UTF8BOM, textfile.UTF16LEBOM, textfile.UTF16BEBOM} {
		f := newPinnedDiskFixture(t, nil)
		raw, err := textfile.EncodeBounded("aé😀\r\n", encoding, textfile.LimitsForRaw(1024))
		testutil.FailErr(t, "textfile.EncodeBounded failed", err)
		if err = os.WriteFile(filepath.Join(f.dir, "source"), raw, 0600); err != nil {
			testutil.FailErr(t, "write file", err)
		}
		source, err := f.revisions.CaptureSource(t.Context(), f.tctx, "source")
		testutil.FailErr(t, "f.revisions.CaptureSource failed", err)
		pin := source.Revision
		source.Close()
		if err = f.revisions.Verify(t.Context(), f.tctx, pin); err != nil {
			t.Fatalf("%s %v", encoding, err)
		}
		raw[len(raw)-1] ^= 1
		if err = os.WriteFile(filepath.Join(f.dir, "source"), raw, 0600); err != nil {
			testutil.FailErr(t, "write file", err)
		}
		var conflict *ExecutionRevisionConflict
		if err = f.revisions.Verify(t.Context(), f.tctx, pin); !errors.As(err, &conflict) {
			t.Fatalf("%s moved source verified: %v", encoding, err)
		}
	}
	f := newPinnedDiskFixture(t, map[string]string{"binary": "a\x00b"})
	captured, err := f.revisions.CaptureBytes(t.Context(), f.tctx, "binary", 1024)
	testutil.FailErr(t, "f.revisions.CaptureBytes failed", err)
	pin := captured.Revision
	captured.Close()
	pin.Representation = toolcontract.UTF8SourceBytes
	var conflict *ExecutionRevisionConflict
	if err = f.revisions.Verify(t.Context(), f.tctx, pin); !errors.As(err, &conflict) {
		t.Fatalf("binary acquired text authority: %v", err)
	}
}

func TestBufferedBytesRefusesGrowthWithoutLosingPriorBody(t *testing.T) {
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 10, State: 96 << 10})
	testutil.FailErr(t, "toolcontract.NewProgramMemory failed", err)
	buffer, err := (ExecutionRevisions{Memory: memory}).NewBufferedBytes(t.Context(), 128<<10, "whole_file_bytes")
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
	buffer, err := (ExecutionRevisions{Memory: memory}).NewBufferedBytes(t.Context(), 4096, "record_bytes")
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

func TestCaptureBufferBounds(t *testing.T) {
	t.Parallel()

	t.Run("exact limit succeeds and one past limit fails", func(t *testing.T) {
		t.Parallel()
		var rev ExecutionRevisions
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
		} else if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "COMMAND_LIMIT_EXCEEDED" {
			t.Fatalf("err = %v, want COMMAND_LIMIT_EXCEEDED", err)
		}
	})

	t.Run("direct captureBuffer.Append enforces limit and nonpositive cap", func(t *testing.T) {
		t.Parallel()
		cb := captureBuffer{ctx: context.Background(), maximum: 8}
		defer cb.Close()
		testutil.FailErr(t, "append exact", cb.Append([]byte("12345678")))
		if err := cb.Append([]byte("9")); err == nil {
			t.Fatal("expected error appending past captureBuffer maximum")
		}
		zero := captureBuffer{ctx: context.Background(), maximum: 0}
		if err := zero.Append([]byte("a")); err == nil {
			t.Fatal("expected error appending to zero-maximum captureBuffer")
		}
	})

	t.Run("ReadWholeInput rejects one byte over limit", func(t *testing.T) {
		t.Parallel()
		var rev ExecutionRevisions
		buf, err := rev.ReadWholeInput(context.Background(), strings.NewReader("12345"), 5)
		testutil.FailErr(t, "exact ReadWholeInput", err)
		if string(buf.Bytes) != "12345" {
			t.Fatalf("Bytes = %q, want 12345", string(buf.Bytes))
		}
		buf.Close()

		if _, err := rev.ReadWholeInput(context.Background(), strings.NewReader("123456"), 5); err == nil {
			t.Fatal("expected error reading one byte over limit")
		}
	})
}
