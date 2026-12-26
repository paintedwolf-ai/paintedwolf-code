//go:build unix

package testutil

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPendingWaitReportsRunWhileWaitsComeAndGo(t *testing.T) {
	var out bytes.Buffer
	pendingWaits.Lock()
	previous := pendingWaits.out
	pendingWaits.out = &out
	pendingWaits.Unlock()
	t.Cleanup(func() {
		pendingWaits.Lock()
		pendingWaits.out = previous
		pendingWaits.Unlock()
	})

	const rounds = 200
	signals := make(chan os.Signal)
	reported := make(chan struct{})
	go func() {
		defer close(reported)
		reportTerminalWaits(signals, io.Discard)
	}()

	var waits sync.WaitGroup
	for worker := range 4 {
		waits.Go(func() {
			for round := range rounds {
				trackWait(t, fmt.Sprintf("worker %d round %d", worker, round))()
			}
		})
	}
	// testing.M.Run reassigns os.Stderr with no ordering against a signal.
	stderr := os.Stderr
	waits.Go(func() {
		for range rounds {
			os.Stderr = stderr
		}
	})
	for range rounds {
		signals <- os.Interrupt
	}
	waits.Wait()
	close(signals)
	<-reported

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) < rounds {
		t.Fatalf("got %d report lines for %d signals", len(lines), rounds)
	}
	for _, line := range lines {
		if line != "pending waits: none" && !strings.HasPrefix(line, "pending wait: "+t.Name()+": worker ") {
			t.Fatalf("unexpected report line %q", line)
		}
	}
}

func TestPendingWaitReportBeforeAnyWaitUsesInitStderr(t *testing.T) {
	pendingWaits.Lock()
	previous := pendingWaits.out
	pendingWaits.out = nil
	pendingWaits.Unlock()
	t.Cleanup(func() {
		pendingWaits.Lock()
		pendingWaits.out = previous
		pendingWaits.Unlock()
	})
	var initStderr bytes.Buffer
	if got := pendingWaitsOutput(&initStderr); got != &initStderr {
		t.Fatalf("output before any wait = %T, want the init stderr", got)
	}
}

type blockingWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return len(p), nil
}

func TestAdvisoryWriterBackpressureDoesNotBlockTerminalSignalHandler(t *testing.T) {
	reg := newWaitRegistry()
	done := reg.track("TestBlockedAdvisory", "session idle disposition", WaitPhaseSessionIdlePublication, false)
	defer done()

	advisoryOut := &blockingWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	ticks := make(chan time.Time)
	advisoryDone := make(chan struct{})
	go func() {
		defer close(advisoryDone)
		var now time.Time
		sampler := newWaitAdvisorySampler(reg, 5*time.Second, func() time.Time { return now })
		for tick := range ticks {
			now = tick
			sampler.sample(advisoryOut)
		}
	}()
	defer func() {
		close(advisoryOut.release)
		close(ticks)
		<-advisoryDone
	}()

	// First tick records firstSeen; second tick blocks inside the backpressured advisory writer.
	start := time.Unix(5000, 0)
	ticks <- start
	ticks <- start.Add(5 * time.Second)
	<-advisoryOut.entered

	// While advisory writing is blocked under backpressure, terminal SIGUSR1 reporting still runs.
	var terminalOut bytes.Buffer
	pendingWaits.Lock()
	previous := pendingWaits.out
	pendingWaits.out = &terminalOut
	pendingWaits.Unlock()
	t.Cleanup(func() {
		pendingWaits.Lock()
		pendingWaits.out = previous
		pendingWaits.Unlock()
	})

	signals := make(chan os.Signal, 1)
	terminalDone := make(chan struct{})
	go func() {
		defer close(terminalDone)
		reportTerminalWaits(signals, io.Discard)
	}()
	signals <- os.Interrupt
	close(signals)
	<-terminalDone

	if !strings.Contains(terminalOut.String(), "pending wait") {
		t.Fatalf("terminal signal handler did not write output while advisory writer was blocked: %q", terminalOut.String())
	}
}

func TestMissingOrInvalidCadenceDisablesOnlyAdvisorySampler(t *testing.T) {
	for _, tc := range []struct {
		name   string
		quiet  string
		sample string
	}{
		{name: "missing_cadence", quiet: "600", sample: ""},
		{name: "invalid_cadence", quiet: "600", sample: "not-a-number"},
		{name: "zero_cadence", quiet: "600", sample: "0"},
		{name: "negative_cadence", quiet: "600", sample: "-5"},
		{name: "missing_quiet", quiet: "", sample: "30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(healthQuietSecondsEnv, tc.quiet)
			t.Setenv(healthSampleSecondsEnv, tc.sample)
			if _, _, enabled := parseWaitAdvisoryConfig(); enabled {
				t.Fatalf("advisory sampler should be disabled for quiet=%q sample=%q", tc.quiet, tc.sample)
			}
		})
	}
}
