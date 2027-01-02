//go:build unix

package native

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythondocuments/documentstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestPythonMutationDoorMkdirRespectsUmask(t *testing.T) {
	dir := t.TempDir()
	before := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(before) })

	ledger := &nativefixture.SourceLedger{}
	tctx := nativefixture.LedgerContext(dir, ledger)
	tctx.Identity.SessionID = "sess-py-umask"
	tctx.Identity.Agent = "coordinator"
	tctx.Identity.ToolCallID = "call-py-umask-1"

	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := NewPythonMutationDoor(tctx, roots)
	store := pythondocuments.NewHostDocumentStore(roots, nil, door)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-umask-1",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
	})

	if errno := overlay.Mkdir(t.Context(), "implicit", 0); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Mkdir implicit: errno=%v", errno)
	}
	if errno := overlay.Mkdir(t.Context(), "explicit", 0o755); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Mkdir explicit: errno=%v", errno)
	}
	report, err := documentstest.Publish(t.Context(), overlay)
	testutil.FailErr(t, "settle python mkdirs", err)
	if len(report.Published) != 2 {
		t.Fatalf("expected 2 published dirs, got %+v", report.Published)
	}

	for _, name := range []string{"implicit", "explicit"} {
		info, err := os.Stat(filepath.Join(dir, name))
		testutil.FailErr(t, "stat "+name, err)
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("python mkdir %s under umask 077 created mode %04o, want 0700", name, got)
		}
	}
}
