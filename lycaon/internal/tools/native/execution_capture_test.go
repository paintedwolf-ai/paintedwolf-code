package native

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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

func TestReadOpenedWithMarksWriteDuringReadUnstable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "a.go")
	testutil.FailErr(t, "write initial", os.WriteFile(path, []byte("package p\nfunc A() {}\n"), 0o600))

	tc := testfixture.Context(root)
	boundary := testfixture.Boundary(t)
	mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 8 << 20, State: 8 << 20})
	testutil.FailErr(t, "memory", err)
	revisions := ExecutionRevisions{Boundary: boundary, Memory: mem}

	resolved, err := projectpaths.ResolveRead(t.Context(), boundary, tc, path)
	testutil.FailErr(t, "resolve", err)
	file, err := os.Open(path)
	testutil.FailErr(t, "open", err)

	var got fspath.DiskReadProof
	var observed bool
	ctx := fspath.WithDiskReadObserver(t.Context(), func(proof fspath.DiskReadProof) {
		got = proof
		observed = true
	})

	data, _, release, err := revisions.readOpenedWith(ctx, tc, resolved, file, 1<<20, func(r io.Reader) ([]byte, func(), error) {
		// Modify the open file on disk between obsBefore and obsAfter.
		if writeErr := os.WriteFile(path, []byte("package p\nfunc A() {} // changed during read\n"), 0o600); writeErr != nil {
			return nil, nil, writeErr
		}
		return revisions.readWholeInput(ctx, r, 1<<20, resolved.DisplayPath)
	})
	testutil.FailErr(t, "readOpenedWith", err)
	defer release()
	if len(data) == 0 {
		t.Fatal("expected non-empty bytes")
	}
	if !observed {
		t.Fatal("expected DiskReadProof observer to be called")
	}
	if got.Stable || got.Settled {
		t.Fatalf("expected unstable/unsettled proof after write during read, got %+v", got)
	}
}
