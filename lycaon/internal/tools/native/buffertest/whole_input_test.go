package buffertest

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func TestReadWholeInputLimit(t *testing.T) {
	t.Parallel()
	var rev native.ExecutionRevisions
	buf, err := rev.ReadWholeInput(context.Background(), strings.NewReader("12345"), 5)
	testutil.FailErr(t, "exact ReadWholeInput", err)
	if string(buf.Bytes) != "12345" {
		t.Fatalf("Bytes = %q, want 12345", string(buf.Bytes))
	}
	buf.Close()

	if _, err := rev.ReadWholeInput(context.Background(), strings.NewReader("123456"), 5); err == nil {
		t.Fatal("expected error reading one byte over limit")
	}
}
