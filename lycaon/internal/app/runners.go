package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/workcount"
)

// serveRunnerDrainTimeout bounds runner shutdown before lock release. It fits
// inside the ordered shutdown budget so a runner that ignores cancellation
// cannot push the engine past the shell's graceful-stop wait.
var serveRunnerDrainTimeout = serveDrainTimeout

type runnerMode uint8

const (
	runnerSupervised runnerMode = iota
	runnerStartupOnce
	runnerBackgroundOnce
)

type backgroundRunner struct {
	name       string
	run        func(context.Context) error
	mode       runnerMode
	retryDelay func(attempt int) time.Duration
	// done identifies runners still active at the drain deadline.
	done chan struct{}
}

const (
	backgroundRunnerRetryMin  = 250 * time.Millisecond
	backgroundRunnerRetryMax  = 30 * time.Second
	backgroundRunnerStableRun = time.Minute
)

// serveRunner declares one background runner in start order. afterIntegrity
// runners make irreversible cleanups and wait for a pending store integrity
// audit before their first pass.
type serveRunner struct {
	name           string
	afterIntegrity bool
}

var serveRunners = []serveRunner{
	{name: "boot-recovery"},
	{name: "workflow-deferred-recovery"},
	{name: "store-coupled-reconcile", afterIntegrity: true},
	{name: "wal-checkpointer"},
	{name: "store-maintenance"},
	{name: "store-integrity-audit"},
	{name: "managed-secret-maintenance"},
	{name: "vault-unlock-sweep"},
	{name: "watch-scheduler"},
	{name: "watch-queries"},
	{name: "worker-poller"},
	{name: "scan-runner"},
	{name: "scan-cadence"},
	{name: "warm-runner"},
	{name: "decision-engine-warm"},
	{name: "source-blob-gc", afterIntegrity: true},
	{name: "interrupted-outside-folders"},
	{name: "content-blob-gc", afterIntegrity: true},
	{name: "prompt-attachment-maintenance", afterIntegrity: true},
	{name: "content-density", afterIntegrity: true},
	{name: "history-retention", afterIntegrity: true},
	{name: "debug-retention"},
	{name: "worker-branch-retention", afterIntegrity: true},
	{name: "work-snapshot"},
}

var serveRunnerOrder = func() []string {
	names := make([]string, len(serveRunners))
	for i, runner := range serveRunners {
		names[i] = runner.name
	}
	return names
}()

func (a *ServeApp) registerRunner(name string, run func(context.Context) error) {
	a.runners.runners = append(a.runners.runners, backgroundRunner{name: name, run: run, retryDelay: backgroundRunnerBackoff})
}

func (a *ServeApp) registerOneShotRunner(name string, run func(context.Context) error) {
	a.runners.runners = append(a.runners.runners, backgroundRunner{name: name, run: run, mode: runnerStartupOnce})
}

func (a *ServeApp) registerBackgroundOneShotRunner(name string, run func(context.Context) error) {
	a.runners.runners = append(a.runners.runners, backgroundRunner{name: name, run: run, mode: runnerBackgroundOnce})
}

func (a *ServeApp) startRunners(ctx context.Context) error {
	if a.runners.active || len(a.runners.runners) == 0 {
		return nil
	}
	names := make(map[string]struct{}, len(a.runners.runners))
	for i := range a.runners.runners {
		name := strings.TrimSpace(a.runners.runners[i].name)
		if name == "" || a.runners.runners[i].run == nil {
			return fmt.Errorf("background runner %d requires a name and function", i)
		}
		if a.runners.runners[i].mode > runnerBackgroundOnce {
			return fmt.Errorf("background runner %q has invalid mode", name)
		}
		if a.runners.runners[i].mode == runnerSupervised && a.runners.runners[i].retryDelay == nil {
			return fmt.Errorf("background runner %q requires a retry policy", name)
		}
		if _, duplicate := names[name]; duplicate {
			return fmt.Errorf("background runner %q registered twice", name)
		}
		names[name] = struct{}{}
	}
	runnerCtx, cancel := context.WithCancel(ctx)
	a.runners.cancel = cancel
	a.runners.active = true
	for i := range a.runners.runners {
		r := &a.runners.runners[i]
		if r.mode != runnerStartupOnce {
			continue
		}
		r.done = make(chan struct{})
		runnerStarts.Inc(r.name)
		err := runBackgroundRunnerAttempt(runnerCtx, r)
		close(r.done)
		if err == nil {
			continue
		}
		stopErr := ctx.Err()
		cancel()
		a.runners.cancel = nil
		a.runners.active = false
		if stopErr != nil {
			return stopErr
		}
		return fmt.Errorf("background startup runner %s: %w", r.name, err)
	}
	// Boot is the store work done before background runners start.
	observability.RecordWork("app.boot", db.ProcessWork().Counters())
	for i := range a.runners.runners {
		if a.runners.runners[i].mode == runnerStartupOnce {
			continue
		}
		a.runners.runners[i].done = make(chan struct{})
		r := &a.runners.runners[i]
		runnerStarts.Inc(r.name)
		a.runners.runnersWG.Add(1)
		go func() {
			// Accounting remains outside panic recovery.
			defer a.runners.runnersWG.Done()
			defer close(r.done)
			if r.mode == runnerBackgroundOnce {
				if err := runBackgroundRunnerAttempt(runnerCtx, r); err != nil && runnerCtx.Err() == nil {
					slog.ErrorContext(runnerCtx, "background one-shot runner failed", "runner", r.name, "error", err)
				}
				return
			}
			a.superviseRunner(runnerCtx, r)
		}()
	}
	return nil
}

func (a *ServeApp) superviseRunner(ctx context.Context, runner *backgroundRunner) {
	attempt := 0
	for {
		started := time.Now()
		err := runBackgroundRunnerAttempt(ctx, runner)
		if ctx.Err() != nil || a.storeFailure() != nil {
			return
		}
		if time.Since(started) >= backgroundRunnerStableRun {
			attempt = 0
		}
		attempt++
		delay := runner.retryDelay(attempt)
		slog.ErrorContext(ctx, "background runner stopped; restarting",
			"runner", runner.name, "error", err, "retry_in", delay, "attempt", attempt)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-timer.C:
		}
	}
}

// Background runner starts and attempts by name; a supervised restart is
// another attempt of the same start.
var (
	runnerStarts   = workcount.For("background_runner_starts")
	runnerAttempts = workcount.For("background_runner_attempts")
)

func runBackgroundRunnerAttempt(ctx context.Context, runner *backgroundRunner) (err error) {
	runnerAttempts.Inc(runner.name)
	defer func() {
		if recovered := recover(); recovered != nil {
			observability.LogRecoveredPanic("app.runner."+runner.name, recovered)
			err = fmt.Errorf("runner panic: %v", recovered)
		}
	}()
	err = runner.run(ctx)
	if err == nil && ctx.Err() == nil && runner.mode == runnerSupervised {
		return errors.New("runner exited without cancellation")
	}
	return err
}

func backgroundRunnerBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := backgroundRunnerRetryMin
	for i := 1; i < attempt && delay < backgroundRunnerRetryMax; i++ {
		delay *= 2
	}
	if delay > backgroundRunnerRetryMax {
		return backgroundRunnerRetryMax
	}
	return delay
}

// stopRunnersWithin cancels the runners and waits for them, giving up at the
// earlier of the caller's deadline and the runner drain timeout.
func (a *ServeApp) stopRunnersWithin(ctx context.Context) {
	if !a.runners.active {
		return
	}
	if a.runners.cancel != nil {
		a.runners.cancel()
		a.runners.cancel = nil
	}
	drained := make(chan struct{})
	go func() {
		a.runners.runnersWG.Wait()
		close(drained)
	}()
	timer := time.NewTimer(serveRunnerDrainTimeout)
	defer timer.Stop()
	select {
	case <-drained:
	case <-ctx.Done():
		slog.WarnContext(ctx, "background runners did not stop before the shutdown deadline; continuing shutdown",
			"runners", a.unfinishedRunners())
	case <-timer.C:
		slog.WarnContext(ctx, "background runners did not stop; continuing shutdown",
			"runners", a.unfinishedRunners(), "timeout", serveRunnerDrainTimeout)
	}
	a.runners.active = false
}

// waitForRunners waits for the stopped runners and names those that outlast ctx.
func (a *ServeApp) waitForRunners(ctx context.Context) error {
	for i := range a.runners.runners {
		done := a.runners.runners[i].done
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			if names := a.unfinishedRunners(); len(names) > 0 {
				return fmt.Errorf("runners still active: %s: %w", strings.Join(names, ", "), ctx.Err())
			}
			return nil
		}
	}
	return nil
}

// unfinishedRunners names the runners still executing, for the drain warning.
func (a *ServeApp) unfinishedRunners() []string {
	var names []string
	for i := range a.runners.runners {
		if a.runners.runners[i].done == nil {
			continue
		}
		select {
		case <-a.runners.runners[i].done:
		default:
			names = append(names, a.runners.runners[i].name)
		}
	}
	return names
}
