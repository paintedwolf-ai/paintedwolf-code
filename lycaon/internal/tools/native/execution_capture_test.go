package native

import (
	"context"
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

func TestCaptureDoesNotReuseObservationAfterWrite(t *testing.T) {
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

	floor := fspath.FileChangeFloor(file)
	info, err := revisions.admitOpenedStat(t.Context(), tc, resolved, file)
	testutil.FailErr(t, "admit", err)
	proof := inventoryProof{floor: floor, seen: fspath.ObserveFile(info)}
	testutil.FailErr(t, "replace content", os.WriteFile(path, []byte("package p\nfunc Changed() {}\n"), 0o600))
	data, release, err := revisions.readAdmittedBytes(t.Context(), resolved, file, info, 1<<20, &proof)
	testutil.FailErr(t, "read", err)
	defer release()
	if len(data) == 0 || proof.seen.Known {
		t.Fatalf("read %d bytes with observation %+v after a write", len(data), proof.seen)
	}
}
