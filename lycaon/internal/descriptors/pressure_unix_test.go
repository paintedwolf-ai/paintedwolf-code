//go:build unix

package descriptors

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// Lower the hard limit in a disposable parent before exec, so Go's startup
// adjustment cannot turn the qualification back into a high-limit run.
func TestConstrainedProcess(t *testing.T) {
	const tag = "PW_DESCRIPTOR_TEST_PHASE"
	switch os.Getenv(tag) {
	case "":
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConstrainedProcess$", "-test.v")
		child.Env = append(os.Environ(), tag+"=prepare")
		out, err := child.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatalf("bounded descriptor subprocess failed: %v", err)
		}
	case "prepare":
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: 128, Max: 128}); err != nil {
			if err != nil {
				t.Fatalf("set the subprocess descriptor limit: %v", err)
			}
		}
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConstrainedProcess$", "-test.v")
		// Replace the key using Setenv only in this disposable intermediate child.
		t.Setenv(tag, "bounded")
		out, err := child.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatalf("descriptor pressure subprocess failed: %v", err)
		}
	case "bounded":
		runConstrained(t)
	}
}

func runConstrained(t *testing.T) {
	c := Process()
	before := c.Snapshot()
	if before.Capacity != 128 || !before.Sampled {
		t.Fatalf("invalid budget: %+v", before)
	}
	var held []*os.File
	var leases []*Lease
	defer func() {
		for i, f := range held {
			leases[i].BeforeClose()
			f.Close()
			leases[i].Release()
		}
	}()
	for {
		l, ok := c.TryAcquire(Scan, 1)
		if !ok {
			break
		}
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatalf("open a probe descriptor: %v", err)
		}
		held = append(held, f)
		leases = append(leases, l)
		l.Attach(f.Fd())
	}
	if len(held) == 0 {
		t.Fatal("fixture had no ordinary capacity")
	}
	initial := c.Snapshot()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the probe connection: %v", err)
	}
	accepted := make(chan error, 1)
	go func() {
		conn, e := listener.Accept()
		if e == nil {
			e = conn.Close()
		}
		accepted <- e
	}()
	ctl, ok := c.TryAcquire(Control, 1)
	if !ok {
		t.Fatal("no control slot at ordinary saturation")
	}
	conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial the probe listener: %v", err)
	}
	conn.Close()
	if err := <-accepted; err != nil {
		t.Fatalf("accept the probe connection: %v", err)
	}
	listener.Close()
	ctl.Release()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	critical, err := c.Acquire(ctx, Critical, CriticalSlots)
	if err != nil {
		t.Fatalf("acquire descriptor capacity: %v", err)
	}
	var opens []*os.File
	for range CriticalSlots {
		f, e := os.Open(os.DevNull)
		if e != nil {
			t.Fatal(e)
		}
		opens = append(opens, f)
	}
	sample := ObserveNative()
	if !sample.Available || sample.Count > 128-margin {
		t.Fatalf("protected opens have no headroom: %d", sample.Count)
	}
	for _, f := range opens {
		f.Close()
	}
	critical.Release()
	// External holders can still exhaust the machine outside admission.
	var external []*os.File
	for {
		f, e := os.Open(os.DevNull)
		if errors.Is(e, syscall.EMFILE) {
			c.NoteError(e)
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		external = append(external, f)
	}
	if c.Snapshot().Cause != ProcessLimit {
		t.Fatal("real EMFILE did not latch")
	}
	for _, f := range external {
		f.Close()
	}
	t.Logf("soft/hard=128 baseline=%d ordinary=%d slots-reserved=%d actual-critical-peak=%d", before.Measured, len(held), initial.Reserved, sample.Count)
}
