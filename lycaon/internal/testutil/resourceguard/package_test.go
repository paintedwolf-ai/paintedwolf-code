package resourceguard

import (
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
)

type suiteFunc func() int

func (f suiteFunc) Run() int { return f() }

func TestRunPreservesSourceFailure(t *testing.T) {
	if got := Run(suiteFunc(func() int { return 7 }), Budget{}); got != 7 {
		t.Fatalf("exit = %d, want 7", got)
	}
}

var retainedBySuite []byte

func TestRunAcceptsStoppedGoroutinesAndRetainedMemory(t *testing.T) {
	t.Cleanup(func() { retainedBySuite = nil })
	suite := suiteFunc(func() int {
		done := make(chan struct{})
		go func() { close(done) }()
		<-done
		retainedBySuite = make([]byte, 64<<20)
		return 0
	})
	if got := Run(suite, Budget{}); got != 0 {
		t.Fatalf("suite that stopped its goroutines and kept a cache exit = %d, want 0", got)
	}
}

func TestRunRejectsRetainedGoroutine(t *testing.T) {
	stop, ready := make(chan struct{}), make(chan struct{})
	defer close(stop)
	suite := suiteFunc(func() int { go func() { close(ready); <-stop }(); <-ready; return 0 })
	if got := Run(suite, Budget{Settle: 100 * time.Millisecond}); got != 1 {
		t.Fatalf("leaking suite exit = %d, want 1", got)
	}
}

func TestRunRejectsUntrackedNativeHandle(t *testing.T) {
	// Warm Go's poller and calibrate before introducing exactly one new fd.
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("warm the native descriptor counter: %v", err)
	}
	f.Close()
	var escaped *os.File
	defer func() {
		if escaped != nil {
			escaped.Close()
		}
	}()
	zero := 0
	code := Run(suiteFunc(func() int {
		escaped, err = os.Open(os.DevNull)
		if err != nil {
			t.Fatalf("open the test descriptor that escapes the suite: %v", err)
		}
		return 0
	}), Budget{Goroutines: 16, NativeHandles: &zero, Settle: time.Millisecond})
	if code != 1 {
		t.Fatal("untracked open file escaped native barrier")
	}
}

func TestRunRejectsUnreleasedManagedReservation(t *testing.T) {
	beforeNative := DescriptorCount(t)
	beforeManaged := CaptureHandles()
	var lease *descriptors.Lease
	t.Cleanup(func() { lease.Release() })
	zero := 0
	suite := suiteFunc(func() int {
		var ok bool
		lease, ok = descriptors.Process().TryAcquire(descriptors.Transient, 1)
		if !ok {
			t.Fatal("could not reserve a descriptor slot for the fixture")
		}
		return 0
	})
	if got := Run(suite, Budget{Goroutines: 16, NativeHandles: &zero, Settle: time.Millisecond}); got != 1 {
		t.Fatalf("suite with an unreleased reservation exit = %d, want 1", got)
	}
	if got := DescriptorCount(t); got != beforeNative {
		t.Fatalf("fixture opened a physical descriptor: before %d, after %d", beforeNative, got)
	}
	if err := beforeManaged.Wait(0); err == nil || !strings.Contains(err.Error(), "descriptor lease imbalance in transient") || !strings.Contains(err.Error(), "waited 0s") {
		t.Fatalf("error for the unreleased managed reservation = %v", err)
	}
	lease.Release()
	if err := beforeManaged.Wait(0); err != nil {
		t.Fatalf("managed reservation remained after release: %v", err)
	}
}

func TestRunAcceptsClosingManagedReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		zero := 0
		var lease *descriptors.Lease
		acquired := make(chan struct{})
		done := make(chan int, 1)
		go func() {
			done <- Run(suiteFunc(func() int {
				var ok bool
				lease, ok = descriptors.Process().TryAcquire(descriptors.Outbound, 4)
				if !ok {
					t.Error("could not reserve outbound lease for closing fixture")
					return 1
				}
				close(acquired)
				return 0
			}), Budget{Goroutines: 16, NativeHandles: &zero, Settle: time.Second})
		}()
		<-acquired
		synctest.Wait()
		select {
		case code := <-done:
			lease.Release()
			t.Fatalf("Run returned early (%d) before lease was released", code)
		default:
		}
		lease.Release()
		if got := <-done; got != 0 {
			t.Fatalf("suite with a closing managed reservation exit = %d, want 0", got)
		}
	})
}

func TestLeakCheckedMainAcceptsClosingLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lease *descriptors.Lease
		acquired := make(chan struct{})
		done := make(chan int, 1)
		go func() {
			done <- leakCheckedMain{
				m: suiteFunc(func() int {
					var ok bool
					lease, ok = descriptors.Process().TryAcquire(descriptors.Outbound, 4)
					if !ok {
						t.Error("could not reserve outbound lease for closing fixture")
						return 1
					}
					close(acquired)
					return 0
				}),
			}.Run()
		}()
		<-acquired
		synctest.Wait()
		select {
		case code := <-done:
			lease.Release()
			t.Fatalf("leakCheckedMain returned early (%d) before lease was released", code)
		default:
		}
		lease.Release()
		if got := <-done; got != 0 {
			t.Fatalf("leakCheckedMain with a closing outbound lease exit = %d, want 0", got)
		}
	})
}

func TestLeakCheckedMainRejectsUnreleasedLeaseWithClassAndWait(t *testing.T) {
	before := CaptureHandles()
	var lease *descriptors.Lease
	t.Cleanup(func() { lease.Release() })
	main := leakCheckedMain{
		m: suiteFunc(func() int {
			var ok bool
			lease, ok = descriptors.Process().TryAcquire(descriptors.Outbound, 4)
			if !ok {
				t.Fatal("could not reserve outbound lease for leak fixture")
			}
			return 0
		}),
		handleSettle: 25 * time.Millisecond,
	}
	if got := main.Run(); got != 1 {
		t.Fatalf("leakCheckedMain with an unreleased outbound lease exit = %d, want 1", got)
	}
	err := before.Wait(25 * time.Millisecond)
	if err == nil {
		t.Fatal("Wait succeeded while outbound lease was still held")
	}
	msg := err.Error()
	if !strings.Contains(msg, "descriptor lease imbalance in outbound") || !strings.Contains(msg, "waited ") {
		t.Fatalf("error = %q, want class name 'outbound' and wait duration", msg)
	}
	if strings.Contains(msg, "waited 0s") {
		t.Fatalf("error = %q, want non-zero wait duration", msg)
	}
	lease.Release()
	if err := before.Wait(0); err != nil {
		t.Fatalf("Wait after release failed: %v", err)
	}
}
