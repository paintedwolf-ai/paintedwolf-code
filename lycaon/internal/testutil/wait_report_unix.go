//go:build unix

package testutil

import (
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// The runner sends SIGUSR1 before its backstop ends a run, then SIGQUIT for the stacks.
// When the runner passes both health intervals, a separate process-level goroutine samples
// live waits on that cadence outside any synctest bubble so signal reception is decoupled
// from advisory sampling (writes still share the underlying output descriptor).
func init() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	go reportTerminalWaits(signals, os.Stderr)
	if threshold, cadence, enabled := parseWaitAdvisoryConfig(); enabled {
		ticks := time.NewTicker(cadence).C
		sampler := newWaitAdvisorySampler(pendingWaits, threshold, time.Now)
		go reportAdvisoryWaits(ticks, sampler, os.Stderr)
	}
}

// reportTerminalWaits never reads os.Stderr: testing.M.Run reassigns it with no
// ordering against a signal. Before any wait registers it writes to initStderr.
func reportTerminalWaits(signals <-chan os.Signal, initStderr io.Writer) {
	for range signals {
		writePendingWaits(pendingWaitsOutput(initStderr))
	}
}

func reportAdvisoryWaits(ticks <-chan time.Time, sampler *waitAdvisorySampler, initStderr io.Writer) {
	for range ticks {
		sampler.sample(pendingWaitsOutput(initStderr))
	}
}
