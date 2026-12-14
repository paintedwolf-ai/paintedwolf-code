package native

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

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
