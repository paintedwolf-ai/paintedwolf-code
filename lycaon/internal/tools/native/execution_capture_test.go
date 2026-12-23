package native

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCaptureBufferAppendEnforcesLimitAndNonpositiveCap(t *testing.T) {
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
}
