package command

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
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
	clock             commandprogram.Clock
	once              sync.Once
	cancel            context.CancelFunc
	// ready closes once window is written and the program may launch.
	ready  chan struct{}
	window commandWindow
	// roots are the attached folders the window covers.
	roots []string

	mu                  sync.Mutex
	missed              bool
	launched            bool
	unrecorded          *sourceledger.StartNotRecordedError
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
		roots:                 windowRoots(tc, outsideOnly || workerEligible),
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
		clock: clock,
		ready: make(chan struct{}),
	}
}

// windowRoots are the attached folders a window covers; an outside-only window
// covers none.
func windowRoots(tc tools.ToolContext, outsideOnly bool) []string {
	if outsideOnly {
		return nil
	}
	roots := make([]string, 0, len(tc.Source.Roots))
	for _, root := range tc.Source.Roots {
		roots = append(roots, root.Path)
	}
	return roots
}

// enter returns once the launch may start, holding the window until release. The
// launch's write roots beyond the project join the window first, and an
// unconfined launch leaves nothing beyond the project observed. An error means
// the launch's own context ended, or that the launch can change files and the
// host failed to record how they looked. Observation never takes time the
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
	if w.window.unrecorded != nil {
		return w.unrecordedStart(ctx, w.window.unrecorded, boundary, launchOutside)
	}
	if w.window.open == nil {
		return w.unobserved(ctx)
	}
	if err := w.window.open.AddOutsideRoots(waitCtx, launchOutside); err != nil {
		return w.unrecordedStart(ctx, err, boundary, launchOutside)
	}
	w.window.noteBoundary(boundary)
	release, err := w.window.open.Hold(waitCtx)
	if err != nil {
		return w.unrecordedStart(ctx, err, boundary, launchOutside)
	}
	return release, nil
}

// unrecordedStart refuses a launch that can change observed files when the
// host failed to record them, for the rest of the program. Any other launch
// runs unobserved.
func (w *programWindow) unrecordedStart(ctx context.Context, cause error, boundary confine.Boundary, outside []sourceledger.OutsideRootSpec) (func(), error) {
	w.mu.Lock()
	_ = errors.As(cause, &w.unrecorded)
	unrecorded := w.unrecorded
	w.mu.Unlock()
	if unrecorded == nil || !w.changesObserved(boundary, outside) || ctx.Err() != nil {
		return w.unobserved(ctx)
	}
	return nil, startNotRecordedReject(unrecorded)
}

// changesObserved reports whether the boundary lets a launch write below a
// folder the window covers.
func (w *programWindow) changesObserved(boundary confine.Boundary, outside []sourceledger.OutsideRootSpec) bool {
	if !boundary.Applied {
		return true
	}
	observed := append([]string(nil), w.roots...)
	for _, spec := range outside {
		if spec.Gap == "" {
			observed = append(observed, spec.Path)
		}
	}
	for _, folder := range observed {
		folder = fspath.CanonicalPath(folder)
		for _, writable := range boundary.WriteRoots {
			writable = fspath.CanonicalPath(writable)
			if confine.PathAtOrUnder(writable, folder) || confine.PathAtOrUnder(folder, writable) {
				return true
			}
		}
	}
	return false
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
	return func() {}, nil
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
	missed := w.missed
	outside := append([]string(nil), w.launchedOutside...)
	w.mu.Unlock()
	if w.window.open == nil {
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
