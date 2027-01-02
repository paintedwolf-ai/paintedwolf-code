package scanning

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBindMovedFilesRetriesInOrdinaryRepairWithoutLinkingTwice(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "scan-bind-retry.db")
	bindErr := errors.New("temporary bind failure")
	attempts := 0
	linked := 0

	rt, err := Build(ctx, Dependencies{
		Database: database,
		DataDir:  t.TempDir(),
		Fixtures: ScannerFixtures{Registry: &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}},
		BindMovedFiles: func(_ context.Context, completed api.CodeScan) error {
			if completed.ID != "scan-retry" {
				t.Fatalf("unexpected scan ID %q", completed.ID)
			}
			attempts++
			if attempts == 1 {
				return bindErr
			}
			linked++
			return nil
		},
	})
	testutil.FailErr(t, "build scanning runtime", err)

	rt.Runner.OnTerminal(ctx, api.CodeScan{ID: "scan-retry", Status: api.CodeScanStatusComplete})
	if attempts != 1 || linked != 0 {
		t.Fatalf("after failed OnTerminal: attempts=%d linked=%d, want 1/0", attempts, linked)
	}

	testutil.FailErr(t, "first ordinary repair", rt.Runner.ReconcileTerminal(ctx))
	if attempts != 2 || linked != 1 {
		t.Fatalf("after first ReconcileTerminal: attempts=%d linked=%d, want 2/1", attempts, linked)
	}

	testutil.FailErr(t, "second ordinary repair", rt.Runner.ReconcileTerminal(ctx))
	if attempts != 2 || linked != 1 {
		t.Fatalf("second ReconcileTerminal linked twice: attempts=%d linked=%d, want 2/1", attempts, linked)
	}
}

func TestReconcileTerminalSlowBindDoesNotStarvePeersOrWorkflowTerminals(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "scan-bind-slow-peer.db")
	initialFail := true
	peerLinked := false
	terminalsCalled := false

	rt, err := Build(ctx, Dependencies{
		Database: database,
		DataDir:  t.TempDir(),
		Fixtures: ScannerFixtures{Registry: &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}},
		BindMovedFiles: func(bCtx context.Context, completed api.CodeScan) error {
			if initialFail {
				return errors.New("initial failure")
			}
			if completed.ID == "scan-a-slow" {
				<-bCtx.Done()
				return bCtx.Err()
			}
			if bCtx.Err() != nil {
				return bCtx.Err()
			}
			peerLinked = true
			return nil
		},
		WorkflowTerminals: func(wCtx context.Context, _ string) error {
			if wCtx.Err() != nil {
				return wCtx.Err()
			}
			terminalsCalled = true
			return nil
		},
	})
	testutil.FailErr(t, "build scanning runtime", err)

	rt.Runner.OnTerminal(ctx, api.CodeScan{ID: "scan-a-slow", Status: api.CodeScanStatusComplete})
	rt.Runner.OnTerminal(ctx, api.CodeScan{ID: "scan-b-fast", Status: api.CodeScanStatusComplete})
	initialFail = false
	terminalsCalled = false

	reconcileCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	err = rt.Runner.ReconcileTerminal(reconcileCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReconcileTerminal error = %v, want slow bind DeadlineExceeded", err)
	}
	if !peerLinked {
		t.Fatal("slow bind starved peer scan-b-fast retry")
	}
	if !terminalsCalled {
		t.Fatal("slow bind starved WorkflowTerminals")
	}
}
