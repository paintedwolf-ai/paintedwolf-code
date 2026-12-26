package resourceguard

import (
	"os"
	"strings"
	"testing"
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
	if err := beforeManaged.Check(); err == nil || !strings.Contains(err.Error(), "descriptor lease imbalance") {
		t.Fatalf("error for the unreleased managed reservation = %v", err)
	}
	lease.Release()
	if err := beforeManaged.Check(); err != nil {
		t.Fatalf("managed reservation remained after release: %v", err)
	}
}

func TestLeakCheckWaitsForHandlesStillBeingReleased(t *testing.T) {
	for _, tc := range []struct {
		name     string
		released bool
		settle   time.Duration
		want     int
	}{
		{"released after the suite returns", true, time.Minute, 0},
		{"never released", false, 20 * time.Millisecond, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lease *descriptors.Lease
			t.Cleanup(func() { lease.Release() })
			suite := suiteFunc(func() int {
				var ok bool
				if lease, ok = descriptors.Process().TryAcquire(descriptors.Transient, 1); !ok {
					t.Fatal("could not reserve a descriptor slot for the fixture")
				}
				if tc.released {
					time.AfterFunc(50*time.Millisecond, lease.Release)
				}
				return 0
			})
			if got := (leakCheckedMain{m: suite, settle: tc.settle}).Run(); got != tc.want {
				t.Fatalf("exit = %d, want %d", got, tc.want)
			}
		})
	}
}
