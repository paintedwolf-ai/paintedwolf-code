package command

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// programWindow is one program's observation window, opened by whichever
// external launch reaches it first and shared by every later one, including
// concurrent pipeline stages, nested commands and & jobs. It claims drift only
// while one of those launches holds it, and closes when evaluation ends; a job
// launching after that runs unobserved.
type programWindow struct {
	// due is false where commands are not observed at program start, so launches
	// without outside write roots never wait.
	due bool
	// workerOutsideEligible allows an isolated worker program to open an
	// outside-only window on demand when a launch carries outside write roots.
	workerOutsideEligible bool
	open                  func(context.Context, []sourceledger.OutsideRootSpec) commandWindow
	// unobservedFolders lists what the window was due to cover, for a launch
	// that ran with no window open.
	unobservedFolders func([]sourceledger.OutsideRootSpec) []api.CommandFolderCoverage
	scratch           scratchListing
	clock             commandprogram.Clock
	once              sync.Once
	cancel            context.CancelFunc
	// ready closes once window is written and the program may launch.
	ready  chan struct{}
	window commandWindow

	mu                  sync.Mutex
	settled             bool
	missed              bool
	lateMissed          bool
	launched            bool
	gitRoots            []gitrepo.AttachedRoot
	launchedOutside     []string
	launchedOutsideSpec []sourceledger.OutsideRootSpec
}

func newProgramWindow(tc tools.ToolContext, commandLine string, clock commandprogram.Clock) *programWindow {
	initialOutside := outsideSpecsForWorkspace(tc, outsideRootSpecs(tc))
	due, outsideOnly := commandWindowDue(tc, initialOutside)
	workerEligible := tc.Source.SourceWorkspaceKind == api.SourceWorkspaceKindWorker &&
		tc.Source.Commands != nil && tc.Identity.ProjectID != ""
	return &programWindow{
		due:                   due,
		workerOutsideEligible: workerEligible,
		gitRoots:              attachedGitRoots(tc),
		open: func(ctx context.Context, launchOutside []sourceledger.OutsideRootSpec) commandWindow {
			specs := outsideSpecsForWorkspace(tc, launchOutside)
			if len(specs) == 0 {
				specs = outsideSpecsForWorkspace(tc, outsideRootSpecs(tc))
			}
			return openCommandWindowWithOutside(ctx, tc, "command", commandLine, specs)
		},
		unobservedFolders: func(launchOutside []sourceledger.OutsideRootSpec) []api.CommandFolderCoverage {
			specs := outsideSpecsForWorkspace(tc, launchOutside)
			if len(specs) == 0 {
				specs = outsideSpecsForWorkspace(tc, outsideRootSpecs(tc))
			}
			return unobservedFolders(tc, specs, outsideOnly || workerEligible)
		},
		scratch: scratchListingFor(tc),
		clock:   clock,
		ready:   make(chan struct{}),
	}
}

// enter returns once the launch may start, holding the window until release. The
// launch's write roots beyond the project join the window first, and an
// unconfined launch leaves nothing beyond the project observed. An error means
// the launch's own context ended. Observation never takes time the
// program assigned to its command: a launch with a bound waits at most half of
// what remains, then runs unobserved. The open outlives the launch that began it,
// so a stage's bound does not cost later launches their window.
func (w *programWindow) enter(ctx context.Context, launch tools.ToolContext, boundary confine.Boundary) (func(), error) {
	if w == nil {
		return func() {}, nil
	}
	launchOutside := outsideSpecsForWorkspace(launch, outsideRootSpecs(launch))
	w.mu.Lock()
	w.launched = true
	w.launchedOutside = append(w.launchedOutside, outsidePaths(launchOutside)...)
	w.launchedOutsideSpec = append(w.launchedOutsideSpec, launchOutside...)
	w.mu.Unlock()
	if !w.due && !(w.workerOutsideEligible && len(launchOutside) > 0) {
		return func() {}, nil
	}
	w.once.Do(func() {
		openCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		w.cancel = cancel
		go func() {
			defer close(w.ready)
			w.window = w.open(openCtx, launchOutside)
			// Launches take their holds during the grace this starts.
			w.window.open.ReleaseOpener(ctx)
		}()
	})
	waitCtx, stop := w.boundedWait(ctx)
	defer stop()
	select {
	case <-w.ready:
	case <-waitCtx.Done():
		return w.unobserved(ctx)
	}
	if w.window.open == nil {
		return w.unobserved(ctx)
	}
	if err := w.window.open.AddOutsideRoots(waitCtx, launchOutside); err != nil {
		return w.unobserved(ctx)
	}
	w.window.noteBoundary(boundary)
	release, err := w.window.open.Hold(waitCtx)
	if err != nil {
		return w.unobserved(ctx)
	}
	return release, nil
}

// boundedWait is ctx, ending early at half of any bound on the launch.
func (w *programWindow) boundedWait(ctx context.Context) (context.Context, func()) {
	remaining, bounded := commandprogram.RemainingBound(ctx)
	if !bounded {
		return ctx, func() {}
	}
	waitCtx, cancel := context.WithCancelCause(ctx)
	stopTimer := w.clock.AfterFunc(remaining/2, func() { cancel(errors.New("window wait bound reached")) })
	return waitCtx, func() {
		stopTimer()
		cancel(nil)
	}
}

// unobserved lets a launch run without the window, unless its context ended.
func (w *programWindow) unobserved(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.missed = true
	if w.settled {
		w.lateMissed = true
	}
	return func() {}, nil
}

// reportSavesDuring names what others saved while the programs ran and the files
// no longer hold. A window that did not open in time has no start to ask from.
func (w *programWindow) reportSavesDuring(ctx context.Context, tc tools.ToolContext, report func(context.Context, tools.ToolContext, int64)) {
	if report == nil || !w.launchedExternal() {
		return
	}
	select {
	case <-w.ready:
	default:
		return
	}
	if w.window.open != nil {
		report(context.WithoutCancel(ctx), tc, w.window.open.Ordinal())
	}
}

// settle ends the window when evaluation has ended. An open still in flight has
// no launch left to serve, so it is abandoned.
func (w *programWindow) settle(ctx context.Context) {
	w.once.Do(func() { close(w.ready) })
	if w.cancel != nil {
		w.cancel()
	}
	<-w.ready
	w.mu.Lock()
	w.settled = true
	missed := w.missed
	outside := append([]string(nil), w.launchedOutside...)
	w.mu.Unlock()
	if w.window.open == nil {
		w.scratch.place(ctx)
		if len(outside) > 0 {
			invalidateUnobservedLinkedWriteRoots(w.gitRoots, outside)
		}
		return
	}
	if missed {
		w.window.open.NoteMissedLaunch()
	}
	w.window.closeNow(ctx)
}

// fact states the window on the program's result. An open still in flight or one
// that failed has nothing to state, unless a launch went ahead without it, which
// leaves every folder not observed: a launch stopped during the open started no
// process.
// launchedExternal reports whether the program launched an external process.
func (w *programWindow) launchedExternal() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.launched
}

func (w *programWindow) fact() *hostcmd.SourceWindow {
	var fact *hostcmd.SourceWindow
	select {
	case <-w.ready:
		if w.window.open != nil {
			fact = w.window.fact()
		}
	default:
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.missed {
		return fact
	}
	if fact == nil {
		return &hostcmd.SourceWindow{Coverage: w.unobservedFolders(w.launchedOutsideSpec)}
	}
	w.window.open.NoteMissedLaunch()
	return w.window.fact()
}

// lateFact returns the window observation fact when an external process
// launched in a detached job after evaluation settled the window.
func (w *programWindow) lateFact() *hostcmd.SourceWindow {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	late := w.lateMissed
	w.mu.Unlock()
	if !late {
		return nil
	}
	return w.fact()
}
