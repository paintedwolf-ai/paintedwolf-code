package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	osexec "os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// sequenceRun drives pipe groups and sequenced stages in order.
type sequenceRun struct {
	stages    []Stage
	groups    []StageGroup
	opts      ExecOpts
	call      callStreams
	stdin     io.Reader
	waitDelay time.Duration

	mu        sync.Mutex
	live      []wiredStage
	liveFiles *stageFiles
	killed    bool
	// commitErr stops the plan: a later group must not read a file that did not land.
	commitErr error
	// stopErr is what a stop could not end.
	stopErr error

	waitErrs []error
	// cpu is each waited stage's user and system processor time.
	cpu     [][2]time.Duration
	settled []osprocess.Ended
	// byItself and outputOpen are PipelineResult.EndedByItself and OutputLeftOpen.
	byItself, outputOpen bool
	skipped              []bool
	started              time.Time
	timeout              *TimeoutError

	interrupted error
	closures    []bool

	lastExit       int
	lastPID        int
	lastServedPID  int
	lastExecutable string
}

func newSequenceRun(
	stages []Stage,
	opts ExecOpts,
	call callStreams,
	stdin io.Reader,
	waitDelay time.Duration,
) *sequenceRun {
	skipped := make([]bool, len(stages))
	for i := range skipped {
		skipped[i] = true
	}
	return &sequenceRun{
		stages:    stages,
		groups:    GroupStages(stages),
		opts:      opts,
		call:      call,
		stdin:     stdin,
		waitDelay: waitDelay,
		waitErrs:  make([]error, len(stages)),
		closures:  make([]bool, len(stages)),
		cpu:       make([][2]time.Duration, len(stages)),
		settled:   make([]osprocess.Ended, len(stages)),
		skipped:   skipped,
	}
}

// start launches the first group and returns any launch error immediately.
func (s *sequenceRun) start(ctx context.Context) error {
	s.started = time.Now()
	if len(s.groups) == 0 {
		return errors.New("pipeline requires at least one stage")
	}
	if err := s.startGroup(ctx, s.groups[0]); err != nil {
		return errors.Join(err, s.stopErr)
	}
	return nil
}

// drive waits the first group and runs remaining groups in order.
func (s *sequenceRun) drive(ctx context.Context) {
	s.waitGroup(ctx, s.groups[0])
	for _, group := range s.groups[1:] {
		if !s.shouldRun(group) {
			continue
		}
		if err := s.startGroup(ctx, group); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.timeout = commandTimeout(ctx, s.started)
				return
			}
			// Launch failure leaves remaining stages unrun and records exit -1.
			if !errors.Is(err, context.Canceled) {
				s.recordLaunchFailure(group, err)
			}
			return
		}
		s.waitGroup(ctx, group)
	}
}

// shouldRun evaluates whether connector conditions permit running the group.
func (s *sequenceRun) shouldRun(group StageGroup) bool {
	if s.timeout != nil || s.commitErr != nil || s.stopped() {
		return false
	}
	switch group.Connector {
	case argv.ConnectorAnd:
		return s.lastExit == 0
	case argv.ConnectorOr:
		return s.lastExit != 0
	default:
		return true
	}
}

// startGroup launches one group. What a failed launch leaves running is kept in
// stopErr, beside the error it returns.
func (s *sequenceRun) startGroup(ctx context.Context, group StageGroup) error {
	s.mu.Lock()
	if s.killed {
		s.mu.Unlock()
		return context.Canceled
	}
	s.mu.Unlock()

	stages := s.stages[group.Start:group.End]
	files, err := openStageFiles(s.opts.Redirect, stages)
	if err != nil {
		return err
	}
	wired, err := wirePipelineStages(ctx, stages, s.opts, s.call, files)
	if err != nil {
		files.close()
		return err
	}
	for i := range wired {
		wired[i].cmd.WaitDelay = s.waitDelay
	}
	if err := s.wireStdin(group, stages, wired, files); err != nil {
		s.release(wired)
		files.close()
		return err
	}

	s.mu.Lock()
	if s.killed {
		s.mu.Unlock()
		s.release(wired)
		files.close()
		return context.Canceled
	}
	s.live, s.liveFiles = wired, files
	s.mu.Unlock()

	if err := startWiredStages(ctx, wired, s.opts.Launch, s.opts.Dir, group.Start, s.opts.Started); err != nil {
		s.mu.Lock()
		s.live, s.liveFiles = nil, nil
		s.mu.Unlock()
		s.release(wired)
		files.close()
		return err
	}
	for i := group.Start; i < group.End; i++ {
		s.skipped[i] = false
	}
	if len(wired) > 0 && wired[len(wired)-1].cmd != nil && wired[len(wired)-1].cmd.Process != nil {
		lastCmd := wired[len(wired)-1].cmd
		served := wired[len(wired)-1].guard.servedPID()
		if served <= 0 {
			served = lastCmd.Process.Pid
		}
		s.mu.Lock()
		s.lastPID, s.lastServedPID, s.lastExecutable = lastCmd.Process.Pid, served, preparedExecutablePath(lastCmd)
		s.mu.Unlock()
	}
	return nil
}

func (s *sequenceRun) pid() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPID
}

func (s *sequenceRun) servedPID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastServedPID > 0 {
		return s.lastServedPID
	}
	return s.lastPID
}

// wireStdin feeds each stage its own redirection, the previous stage's pipe,
// or, for the plan's first stage, the call's stdin.
func (s *sequenceRun) wireStdin(group StageGroup, stages []Stage, wired []wiredStage, files *stageFiles) error {
	for i, stage := range stages {
		source := stage.Streams.Stdin
		switch {
		case source.Null:
			wired[i].cmd.Stdin = nil
		case source.Path != "":
			file, err := files.openStdin(source.Path)
			if err != nil {
				return err
			}
			wired[i].cmd.Stdin = file
		case i > 0:
			wired[i].cmd.Stdin = wired[i-1].stdout
		case group.Start == 0 && s.stdin != nil:
			wired[i].cmd.Stdin = s.stdin
		}
	}
	return nil
}

// release frees a group's stages and keeps what their stop left running.
func (s *sequenceRun) release(wired []wiredStage) {
	s.stopErr = errors.Join(s.stopErr, releaseWired(wired))
}

func (s *sequenceRun) waitGroup(ctx context.Context, group StageGroup) {
	s.mu.Lock()
	wired, files := s.live, s.liveFiles
	s.mu.Unlock()
	if len(wired) == 0 {
		return
	}

	waitErrs, interrupted := waitWiredStages(ctx, wired)
	copy(s.waitErrs[group.Start:group.End], waitErrs)
	allLeft := true
	for i, stage := range wired {
		s.closures[group.Start+i] = stage.consumer.expectedClosure(waitErrs[i])
		if state := stage.cmd.ProcessState; state != nil {
			s.cpu[group.Start+i] = [2]time.Duration{state.UserTime(), state.SystemTime()}
		}
		if stage.guard != nil {
			s.settled[group.Start+i] = stage.guard.settledProcesses()
			left, open := stage.guard.leftRunning()
			allLeft, s.outputOpen = allLeft && left, s.outputOpen || open
		} else {
			allLeft = false
		}
	}
	if s.byItself = allLeft && group.End == len(s.stages); s.byItself {
		interrupted = nil // it came too late
	}
	if errors.Is(interrupted, context.DeadlineExceeded) {
		s.timeout = commandTimeout(ctx, s.started)
	} else if interrupted != nil {
		s.interrupted = interrupted
	}
	s.lastExit = s.groupExit(group)

	s.mu.Lock()
	s.live, s.liveFiles = nil, nil
	s.mu.Unlock()
	s.release(wired)
	// The commit outlives the run deadline so output written before it still lands.
	if err := files.commit(context.WithoutCancel(ctx)); err != nil {
		// A group whose output did not land failed, whatever its exit status.
		s.commitErr = fmt.Errorf("%w: %w", ErrRedirectCommit, err)
		s.lastExit = -1
		_, _ = fmt.Fprintf(s.call.stderr, "%v\n", s.commitErr)
	}
	files.close()
}

// recordLaunchFailure marks an unstarted group with a non-zero failure exit
// and keeps the launch error for the run result.
func (s *sequenceRun) recordLaunchFailure(group StageGroup, err error) {
	for i := group.Start; i < group.End; i++ {
		s.skipped[i] = false
		s.waitErrs[i] = fmt.Errorf("%w: %w", ErrStageNotLaunched, err)
	}
	s.lastExit = -1
}

// groupExit returns the rightmost nonzero status after executor-classified
// expected consumer closure, independently of redirect publication.
func (s *sequenceRun) groupExit(group StageGroup) int {
	statuses := make([]int, 0, group.End-group.Start)
	for i := group.Start; i < group.End; i++ {
		if s.stageFailed(i) {
			statuses = append(statuses, exitCodeFromWait(s.waitErrs[i]))
		}
	}
	return toolcontract.RightmostNonzeroStatus(statuses)
}

// lastSignal names the signal that ended the stage groupExit took its status from.
func (s *sequenceRun) lastSignal() string {
	for _, group := range slices.Backward(s.groups) {
		if s.skipped[group.Start] {
			continue
		}
		for i := group.End - 1; i >= group.Start; i-- {
			if s.stageFailed(i) {
				if exitCodeFromWait(s.waitErrs[i]) != s.lastExit {
					return ""
				}
				return terminatingSignal(s.waitErrs[i])
			}
		}
		return ""
	}
	return ""
}

// stageFailed reports a non-zero status, except SIGPIPE ending a stage whose
// reader finished first: that is a successful early-consumer exit.
func (s *sequenceRun) stageFailed(i int) bool {
	if s.closures[i] {
		return false
	}
	return exitCodeFromWait(s.waitErrs[i]) != 0
}

func (s *sequenceRun) stopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.killed
}

// signal delivers sig to the running group's process trees without
// terminating them; SIGKILL ends them at once. It reports whether a live
// stage received it.
func (s *sequenceRun) signal(sig syscall.Signal) bool {
	s.mu.Lock()
	wired := s.live
	s.mu.Unlock()
	delivered := false
	for i := range wired {
		if wired[i].guard == nil {
			continue
		}
		if sig == syscall.SIGKILL {
			wired[i].guard.kill(wired[i].cmd)
			delivered = true
			continue
		}
		delivered = wired[i].guard.relay(wired[i].cmd, sig) || delivered
	}
	return delivered
}

// terminate tears down the running group and prevents subsequent groups from starting.
func (s *sequenceRun) terminate() {
	s.mu.Lock()
	s.killed = true
	wired := s.live
	s.mu.Unlock()
	terminateWired(wired)
}

// ErrBrokerExitUnknown means a brokered launch ended without the broker
// reporting the target's exit. The relay's own status is not the target's.
var ErrBrokerExitUnknown = errors.New("the launch broker did not report the program's exit")

// ErrStageNotLaunched marks a sequenced stage whose process never started.
var ErrStageNotLaunched = errors.New("stage did not launch")

// ErrRedirectCommit marks redirected output that did not land.
var ErrRedirectCommit = errors.New("commit redirected output")

// finalize builds the execution result from recorded stage state.
func (s *sequenceRun) finalize(buf []byte, truncated bool, maxOut int) (*PipelineResult, error) {
	stageRuns := make([]StageRun, len(s.stages))
	for _, group := range s.groups {
		for i := group.Start; i < group.End; i++ {
			stage := s.stages[i]
			stageRuns[i] = StageRun{
				Command: stage.EchoLine(),
				Skipped: s.skipped[i],
			}
			if i > 0 {
				stageRuns[i].Connector = stage.Connector.OrPipe()
			}
			if !s.skipped[i] {
				code := exitCodeFromWait(s.waitErrs[i])
				if s.closures[i] && !killedBySIGPIPE(s.waitErrs[i]) {
					code = 0
				}
				stageRuns[i].ExitCode = &code
				stageRuns[i].UserTime, stageRuns[i].SystemTime = s.cpu[i][0], s.cpu[i][1]
				stageRuns[i].SettledProcesses = s.settled[i]
				stageRuns[i].Failed = s.stageFailed(i)
				stageRuns[i].expectedConsumerClosure = s.closures[i]
			}
		}
	}
	var settledTotal osprocess.Ended
	for _, stage := range stageRuns {
		settledTotal = settledTotal.Merge(stage.SettledProcesses)
	}
	res := &PipelineResult{
		Stages:           stageRuns,
		ExitCode:         s.lastExit,
		Signal:           s.lastSignal(),
		Output:           buf,
		TimedOut:         s.timeout != nil,
		Interrupted:      s.interrupted,
		SettledProcesses: settledTotal,
		EndedByItself:    s.byItself,
		OutputLeftOpen:   s.outputOpen,
	}
	// A stage that never started has no exit status to explain the failure.
	var launchErr error
	for _, err := range s.waitErrs {
		if errors.Is(err, ErrStageNotLaunched) || errors.Is(err, ErrBrokerExitUnknown) {
			launchErr = err
			break
		}
	}
	// A stop can come with a failure of its own, and each needs its own remedy.
	var failures []error
	if s.timeout != nil {
		failures = append(failures, s.timeout)
	}
	if err := errors.Join(append(failures, s.commitErr, s.stopErr)...); err != nil {
		return res, errors.Join(err, launchErr)
	}
	if err := s.opts.Launch.Confinement.SocketError(); err != nil {
		return res, err
	}
	if launchErr != nil {
		return res, launchErr
	}
	if truncated {
		return res, fmt.Errorf("%w at %d bytes", ErrOutputTruncated, maxOut)
	}
	if res.ExitCode != 0 {
		return res, nil
	}
	for _, group := range s.groups {
		for i := group.Start; i < group.End; i++ {
			err := s.waitErrs[i]
			if s.skipped[i] || err == nil || errors.Is(err, osexec.ErrWaitDelay) || s.closures[i] {
				continue
			}
			var exitErr *osexec.ExitError
			if errors.As(err, &exitErr) {
				continue
			}
			return res, err
		}
	}
	return res, nil
}
