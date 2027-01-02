package bgprocess

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	processKindPipeline = ""
	processKindPTY      = "pty"
)

// Process is one running or completed background pipeline or pty handle.
type Process struct {
	Handle        string
	SessionID     string
	ProjectID     string
	RootSessionID string
	rootID        string
	Stages        []hostcmd.StageResult
	kind          string
	mode          JobMode
	running       bool
	// silent jobs count only against the awaited concurrency ceiling.
	silent    bool
	wroteTold bool // the first write was announced
	continued bool // The foreground program handed execution to a job.
	run       processruns.Run
	// settling turns true when the program has ended. running and hasExit turn
	// only once that end is recorded.
	settling bool

	processRuntimeState
	processIOState
	processConfinementState
}

type processRuntimeState struct {
	stopped           bool
	exitCode          int
	hasExit           bool
	settledProcesses  osprocess.Ended
	outputLeftOpen    bool
	activityState     api.CommandActivityState
	startedAt         time.Time
	finishedAt        time.Time
	timeout           time.Duration
	reason            TerminationReason
	terminalPublished bool
	discarded         bool
	done              chan struct{}
	cancel            context.CancelFunc
	cancelCause       context.CancelCauseFunc
	onStop            func(TerminationReason)
	stopClosed        chan struct{}
	async             *exec.AsyncPipeline
	// personWaits counts open waits on a person; personWaited sums the closed ones.
	personWaits         int
	personWaitSince     time.Time
	personWaited        time.Duration
	completedPersonWait *time.Duration
	programStopCode     string
	unstarted           UnstartedStatements
	// stopLeft is what a stop of the job could not end.
	stopLeft error
}

// noteStopLocked keeps what a stop of the job reported as incomplete, and for its
// session longer than the job itself.
func (r *processTable) noteStopLocked(p *Process, err error) {
	if !errors.Is(err, exec.ErrStopIncomplete) {
		return
	}
	p.stopLeft = err
	if r.leftPrograms == nil {
		r.leftPrograms = make(map[string]bool)
	}
	r.leftPrograms[p.SessionID] = true
}

func (p *Process) settledLocked() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *Process) livenessLocked() api.JobLiveness {
	if p == nil || p.hasExit || !p.running {
		return ""
	}
	if p.livenessUnknown {
		return api.JobLivenessUnknown
	}
	return api.JobLivenessActive
}

func (p *Process) settledActivityLocked() *api.BackgroundProcessActivity {
	if !p.hasExit {
		return nil
	}
	if p.reason == TerminationTimedOut {
		return &api.BackgroundProcessActivity{State: api.CommandActivityStateFailed, Outcome: "Timed out"}
	}
	if p.reason != "" && p.reason != TerminationExited {
		return &api.BackgroundProcessActivity{State: api.CommandActivityStateInterrupted, Outcome: "Interrupted"}
	}
	// A process no program settled is judged by its exit alone.
	state := p.activityState
	switch state {
	case "":
		if p.failure != nil || p.exitCode != 0 {
			return &api.BackgroundProcessActivity{State: api.CommandActivityStateFailed, Outcome: fmt.Sprintf("Failed · exit %d", p.exitCode)}
		}
		return &api.BackgroundProcessActivity{State: api.CommandActivityStateCompleted, Outcome: fmt.Sprintf("Completed · exit %d", p.exitCode)}
	case api.CommandActivityStateRefused:
		return &api.BackgroundProcessActivity{State: state, Outcome: "Refused"}
	case api.CommandActivityStateInterrupted:
		return &api.BackgroundProcessActivity{State: state, Outcome: "Interrupted"}
	case api.CommandActivityStateFailed:
		return &api.BackgroundProcessActivity{State: state, Outcome: fmt.Sprintf("Failed · exit %d", p.exitCode)}
	case api.CommandActivityStateCompleted:
		return &api.BackgroundProcessActivity{State: state, Outcome: fmt.Sprintf("Completed · exit %d", p.exitCode)}
	case api.CommandActivityStateRunning, api.CommandActivityStateWaiting, api.CommandActivityStateUnknown:
	}
	return &api.BackgroundProcessActivity{State: api.CommandActivityStateUnknown, Outcome: "Outcome unknown"}
}

type processIOState struct {
	buffer        *RingBuffer
	pty           exec.PTY
	ptyOutputDone chan struct{}
	eventCtx      context.Context
	readCursor    int64
	// screen tracks terminal state without advancing readCursor.
	screen      *ptyScreen
	finalScreen *ScreenSnapshot
	// publishMu keeps screening and publication in one order.
	publishMu     sync.Mutex
	safePublished string
	// withheld stores masked absolute ranges. Guarded by publishMu.
	withheld []cursorRange
	// screenedThrough is how far the last screening of the buffer reached, and
	// lostAt the latest buffer start that lies past it. Guarded by publishMu.
	screenedThrough, lostAt int64
	originTool              string
	toolCallID              string
	// failure is the run error the exit status does not carry.
	failure *hostcmd.ExecFailure
}

type processConfinementState struct {
	isCheck           bool
	sourceRevision    string
	sourceRootDigest  string
	verificationStart hostcmd.VerificationStartSnapshot
	cwd               string
	runID             string
	userIntentID      string
	workflowRunID     string
	runKey            string
	boundary          confine.Boundary
	facts             confine.SpawnFacts
	// program holds a program job's stage confinement.
	program            programStages
	settledObservation *confine.Observation
	programReceipt     *ProgramReceipt
	failuresTold       failureWatermark
	// noticeCtx is what the job's refusal notices are sent under, once it had one.
	noticeCtx       context.Context
	livenessUnknown bool
	resources       completionResources
}

// cursorRange is one absolute byte range of a process's output stream.
type cursorRange struct{ start, end int64 }

// completionResources stay owned by the process until transfer or discard.
// Process-held resources move under the process table lock.
type completionResources struct {
	programStop    ProgramStop
	feedback       []api.ToolFeedback
	indexWatch     indexwatch.Snapshot
	releaseNotices func()
}

func (r *completionResources) take() completionResources {
	owned := *r
	*r = completionResources{}
	return owned
}

func (r completionResources) release() {
	if r.releaseNotices != nil {
		r.releaseNotices()
	}
	r.indexWatch.Release()
}
