package toolcontract

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProgramMemoryRefusesWithoutWaitingAndReleasesOnce(t *testing.T) {
	memory, err := NewProgramMemory(ProgramMemoryLimits{Working: 100, State: 10})
	if err != nil {
		testutil.FailErr(t, "create bounded program memory", err)
	}
	first, err := memory.Reserve(t.Context(), 60)
	if err != nil {
		testutil.FailErr(t, "reserve working memory", err)
	}
	state, err := memory.ReserveProgramState(t.Context(), 10)
	if err != nil {
		testutil.FailErr(t, "reserve persistent program state", err)
	}
	var limit *ProgramMemoryLimitError
	if _, err := memory.Reserve(t.Context(), 41); !errors.As(err, &limit) || limit.LimitID != "evaluation_memory_bytes" || limit.Maximum != 100 || limit.Observed != 101 || limit.Error() == "" {
		t.Fatalf("working overflow %v", err)
	}
	if _, err := memory.ReserveProgramState(t.Context(), 1); !errors.As(err, &limit) || limit.LimitID != "program_state_bytes" {
		t.Fatalf("state overflow %v", err)
	}
	if got := memory.InUse(); got != (ProgramMemoryUsage{Working: 60, State: 10}) || memory.AvailableWorking() != 40 {
		t.Fatalf("in use %+v", got)
	}
	first()
	first()
	state()
	if got := memory.InUse(); got != (ProgramMemoryUsage{}) || memory.AvailableWorking() != 100 {
		t.Fatalf("double release changed accounting %+v", got)
	}
	if got := memory.Peak(); got != (ProgramMemoryUsage{Working: 60, State: 10}) || memory.Reservations() != 2 {
		t.Fatalf("peak %+v", got)
	}
	again, err := memory.Reserve(t.Context(), 100)
	if err != nil {
		t.Fatalf("released capacity not reusable: %v", err)
	}
	if memory.AvailableWorking() != 0 {
		t.Fatalf("full account available capacity = %d", memory.AvailableWorking())
	}
	again()
}

func TestProgramMemoryRejectsInvalidRequests(t *testing.T) {
	if _, err := NewProgramMemory(ProgramMemoryLimits{Working: 1}); err == nil {
		t.Fatal("missing state account admitted")
	}
	memory, err := NewProgramMemory(ProgramMemoryLimits{Working: 1, State: 1})
	if err != nil {
		testutil.FailErr(t, "create minimal program memory", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := memory.Reserve(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reservation %v", err)
	}
	if _, err := memory.Reserve(t.Context(), -1); err == nil {
		t.Fatal("negative reservation admitted")
	}
	var missing *ProgramMemory
	if _, err := missing.ReserveProgramState(t.Context(), 1); err == nil {
		t.Fatal("nil ledger admitted")
	}
}

func TestProgramMemoryConcurrentReservationsNeverExceedCapacity(t *testing.T) {
	memory, err := NewProgramMemory(ProgramMemoryLimits{Working: 64, State: 1})
	if err != nil {
		testutil.FailErr(t, "create concurrent reservation ledger", err)
	}

	// Barrier phase: 16 concurrent size-8 reservations against a 64-byte ledger
	// must admit exactly 8 and refuse 8 with *ProgramMemoryLimitError while held.
	const contenders = 16
	start := make(chan struct{})
	releaseAll := make(chan struct{})
	var attempted, finished sync.WaitGroup
	var admitted, refused, unexpectedErr atomic.Int64
	attempted.Add(contenders)
	finished.Add(contenders)
	for range contenders {
		go func() {
			defer finished.Done()
			<-start
			release, err := memory.Reserve(t.Context(), 8)
			if err == nil {
				admitted.Add(1)
				attempted.Done()
				<-releaseAll
				release()
				return
			}
			var limit *ProgramMemoryLimitError
			if errors.As(err, &limit) && limit.LimitID == "evaluation_memory_bytes" {
				refused.Add(1)
			} else {
				unexpectedErr.Add(1)
			}
			attempted.Done()
		}()
	}
	close(start)
	attempted.Wait()
	if admitted.Load() != 8 || refused.Load() != 8 || unexpectedErr.Load() != 0 {
		close(releaseAll)
		finished.Wait()
		t.Fatalf("barrier results: admitted=%d refused=%d unexpected=%d, want 8/8/0", admitted.Load(), refused.Load(), unexpectedErr.Load())
	}
	if memory.InUse().Working != 64 || memory.Peak().Working != 64 {
		close(releaseAll)
		finished.Wait()
		t.Fatalf("at barrier: inUse=%+v peak=%+v, want Working=64/64", memory.InUse(), memory.Peak())
	}
	close(releaseAll)
	finished.Wait()
	if memory.InUse().Working != 0 {
		t.Fatalf("after barrier release: inUse=%+v, want 0", memory.InUse())
	}

	// High-contention churn phase: never exceed capacity and admit work.
	var wg sync.WaitGroup
	var churnAdmitted, churnUnexpected atomic.Int64
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				release, err := memory.Reserve(t.Context(), 8)
				if err == nil {
					churnAdmitted.Add(1)
					release()
					continue
				}
				var limit *ProgramMemoryLimitError
				if !errors.As(err, &limit) {
					churnUnexpected.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if churnAdmitted.Load() == 0 || churnUnexpected.Load() != 0 {
		t.Fatalf("churn admitted=%d unexpected=%d", churnAdmitted.Load(), churnUnexpected.Load())
	}
	if memory.Peak().Working > 64 || memory.InUse().Working != 0 {
		t.Fatalf("peak %+v in use %+v", memory.Peak(), memory.InUse())
	}
}

func TestCatalogProgramMemoryLimitsUseFrozenCatalog(t *testing.T) {
	limits, err := CatalogProgramMemoryLimits()
	if err != nil {
		testutil.FailErr(t, "load frozen catalog memory limits", err)
	}
	catalog, err := LanguageV1()
	if err != nil {
		testutil.FailErr(t, "load frozen language catalog", err)
	}
	want := ProgramMemoryLimits{}
	for _, limit := range catalog.Language.Limits {
		switch limit.ID {
		case "evaluation_memory_bytes":
			want.Working = limit.Maximum
		case "program_state_bytes":
			want.State = limit.Maximum
		}
	}
	if limits != want || want.Working == 0 || want.State == 0 {
		t.Fatalf("limits %+v want %+v", limits, want)
	}
}

func TestProgramMemoryCheckWorking(t *testing.T) {
	var nilMem *ProgramMemory
	if err := nilMem.CheckWorking(t.Context(), 1); err == nil {
		t.Fatal("expected error for nil ProgramMemory")
	}
	mem, err := NewProgramMemory(ProgramMemoryLimits{Working: 32, State: 64})
	if err != nil {
		t.Fatalf("NewProgramMemory: %v", err)
	}
	if err := mem.CheckWorking(t.Context(), -1); err == nil {
		t.Fatal("expected error for negative charge")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := mem.CheckWorking(canceled, 8); err == nil {
		t.Fatal("expected error for canceled context")
	}
	if err := mem.CheckWorking(t.Context(), 24); err != nil {
		t.Fatalf("CheckWorking(24) failed: %v", err)
	}
	if mem.Peak().Working != 24 || mem.InUse().Working != 0 {
		t.Fatalf("peak=%+v inUse=%+v, want peak.Working=24 inUse.Working=0", mem.Peak(), mem.InUse())
	}
	if err := mem.CheckWorking(t.Context(), 33); err == nil {
		t.Fatal("expected working memory limit error")
	}
}
