package bgprocess

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestProjectionTextBounds(t *testing.T) {
	t.Parallel()

	t.Run("accepts up to exact budget and caps growth at budget", func(t *testing.T) {
		t.Parallel()
		mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1024, State: 1024})
		testutil.FailErr(t, "NewProgramMemory", err)
		w := projectionText{ctx: context.Background(), memory: mem, limit: 16}

		n, err := w.Write([]byte("0123456789"))
		testutil.FailErr(t, "first write", err)
		if n != 10 {
			t.Fatalf("wrote %d, want 10", n)
		}
		// Second write reaches exact 16-byte limit; doubled capacity (20) must be clamped to 16.
		n, err = w.Write([]byte("abcdef"))
		testutil.FailErr(t, "second write", err)
		if n != 6 {
			t.Fatalf("wrote %d, want 6", n)
		}
		if string(w.data) != "0123456789abcdef" {
			t.Fatalf("data = %q, want 0123456789abcdef", string(w.data))
		}
		if cap(w.data) > 16 || w.charged > 16 {
			t.Fatalf("cap=%d charged=%d, want <= 16", cap(w.data), w.charged)
		}
	})

	t.Run("rejects one byte past budget without mutating data", func(t *testing.T) {
		t.Parallel()
		mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1024, State: 1024})
		testutil.FailErr(t, "NewProgramMemory", err)
		w := projectionText{ctx: context.Background(), memory: mem, limit: 16}

		_, err := w.Write([]byte("0123456789abcdef"))
		testutil.FailErr(t, "fill to budget", err)
		if _, err := w.Write([]byte("x")); err == nil {
			t.Fatal("expected error writing one byte past budget")
		}
		if string(w.data) != "0123456789abcdef" {
			t.Fatalf("data mutated on rejected write: %q", string(w.data))
		}
	})
}
