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
// When the runner passes the health quiet interval, the same process-level reporter
// samples live waits on the health cadence outside any synctest bubble.
func init() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	threshold, cadence, enabled := parseWaitAdvisoryConfig()
	var ticks <-chan time.Time
	var sampler *waitAdvisorySampler
	if enabled {
		ticks = time.NewTicker(cadence).C
		sampler = newWaitAdvisorySampler(pendingWaits, threshold, time.Now)
	}
	go reportPendingWaitsLoop(signals, ticks, sampler, os.Stderr)
}

// reportPendingWaits never reads os.Stderr: testing.M.Run reassigns it with no
// ordering against a signal. Before any wait registers it writes to initStderr.
func reportPendingWaits(signals <-chan os.Signal, initStderr io.Writer) {
	reportPendingWaitsLoop(signals, nil, nil, initStderr)
}

func reportPendingWaitsLoop(
	signals <-chan os.Signal,
	ticks <-chan time.Time,
	sampler *waitAdvisorySampler,
	initStderr io.Writer,
) {
	for {
		select {
		case _, ok := <-signals:
			if !ok {
				return
			}
			writePendingWaits(pendingWaitsOutput(initStderr))
		case _, ok := <-ticks:
			if !ok {
				ticks = nil
				continue
			}
			if sampler != nil {
				sampler.sample(pendingWaitsOutput(initStderr))
			}
		}
	}
}
