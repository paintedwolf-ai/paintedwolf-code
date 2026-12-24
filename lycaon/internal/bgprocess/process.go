package bgprocess

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/indexwatch"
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
	Stages        []hostcmd.StageResult
	kind          string
	mode          JobMode
	running       bool
	// silent jobs count only against the awaited concurrency ceiling.
	silent    bool
	continued bool // The foreground program handed execution to a job.
	run       processruns.Run
	// endMu is held while the job's final output and then its ended record are
	// published. ended turns true between the two; hasExit is already true when
	// the program exits.
	endMu sync.Mutex
	ended bool
	// recorded turns true after the ended record is written or refused.
	recorded bool
	// endReturned marks a program whose starting call returned its end.
	endReturned bool

	processRuntimeState
	processIOState
	processConfinementState
}

type processRuntimeState struct {
	stopped           bool
	exitCode          int
	exitSignal        string
	hasExit           bool
	settledProcesses  int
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
}

// exitShownLocked reports whether readers may show the job's exit. A command's
// exit waits for its ended record, so whoever is shown it finds what the
// session is owed for it. A terminal has no record.
func (p *Process) exitShownLocked() bool {
	return p.hasExit && (p.recorded || p.kind == processKindPTY)
}

// runningShownLocked reports whether readers may still count the job as running.
// Between a command's exit and its ended record it is.
func (p *Process) runningShownLocked() bool {
	return p.running || (p.hasExit && !p.exitShownLocked())
}

func (p *Process) livenessLocked() api.JobLiveness {
	if p == nil || !p.runningShownLocked() {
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
	withheld   []cursorRange
	originTool string
	toolCallID string
	// failure is the run error the exit status does not carry.
	failure *hostcmd.ExecFailure
}

type processConfinementState struct {
	isCheck          bool
	sourceRevision   string
	sourceRootDigest string
	cwd              string
	runID            string
	userIntentID     string
	workflowRunID    string
	runKey           string
	boundary         confine.Boundary
	facts            confine.SpawnFacts
	// program holds a program job's stage confinement.
	program            programStages
	settledObservation *confine.Observation
	programReceipt     *ProgramReceipt
	// refusalsShown counts the refusals a result has already shown.
	refusalsShown int
	// refusalNotice gathers a burst of refusals before one notice.
	refusalNotice   *time.Timer
	livenessUnknown bool
	resources       completionResources
}

// cursorRange is one absolute byte range of a process's output stream.
type cursorRange struct{ start, end int64 }

// completionResources stay owned by the process until transfer or discard.
// Process-held resources move under the process table lock.
type completionResources struct {
	programStop    ProgramStop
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
