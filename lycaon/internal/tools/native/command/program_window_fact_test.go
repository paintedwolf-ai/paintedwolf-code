package command

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A launch stopped during the open started no process, so nothing states that one
// ran unobserved.
func TestLaunchStoppedDuringTheOpenReportsNoWindowFact(t *testing.T) {
	entered := make(chan struct{})
	window := &programWindow{due: true, clock: commandprogram.SystemClock(), ready: make(chan struct{}), open: func(ctx context.Context, _ []sourceledger.OutsideRootSpec) commandWindow {
		close(entered)
		<-ctx.Done()
		return commandWindow{unobserved: []api.CommandFolderCoverage{{Folder: "/work", Coverage: "not_observed", Reason: "baseline_incomplete"}}}
	}}
	launch, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := window.enter(launch, tools.ToolContext{}, confine.Boundary{Applied: true})
		done <- err
	}()
	testutil.AwaitClosed(t, "the open began", entered)
	stop()
	if err := testutil.Receive(t, "the stopped launch", done); !errors.Is(err, context.Canceled) {
		t.Fatalf("enter = %v, want the stop", err)
	}
	window.settle(t.Context())
	if fact := window.fact(); fact != nil {
		t.Fatalf("fact = %+v, want none", fact)
	}
}

// A worker program with populated scratch and shared-temp gap input opens no
// window for an untargeted stage, and still opens an outside-only window when a
// later stage carries an explicit target.
func TestWorkerProgramLateEligibleLaunchOpensWindowAfterUntargetedStage(t *testing.T) {
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })
	scratchDir := fspath.CanonicalPath(t.TempDir())
	explicitDir := fspath.CanonicalPath(t.TempDir())
	outsideRef := projectroot.OutsideRef("outside-1")
	var openedSpecs []sourceledger.OutsideRootSpec
	openCount := 0
	window := &programWindow{
		workerOutsideEligible: true,
		clock:                 commandprogram.SystemClock(),
		ready:                 make(chan struct{}),
		open: func(_ context.Context, specs []sourceledger.OutsideRootSpec) commandWindow {
			openCount++
			openedSpecs = append([]sourceledger.OutsideRootSpec(nil), specs...)
			return commandWindow{}
		},
		unobservedFolders: func(specs []sourceledger.OutsideRootSpec) []api.CommandFolderCoverage {
			return unobservedFolders(tools.ToolContext{}, specs, true)
		},
	}

	// Stage 1: untargeted worker launch with populated session scratch (implicit)
	// and a shared-temp grant -> must NOT open any window.
	untargeted := tools.ToolContext{
		Source: tools.InvocationSource{SourceWorkspaceKind: api.SourceWorkspaceKindWorker, OutsideRoot: outsideRef},
		Host:   tools.InvocationHost{SessionScratchDir: scratchDir},
		Files:  tools.InvocationFiles{GrantedWriteRoots: []string{"/tmp"}},
	}
	release1, err := window.enter(t.Context(), untargeted, confine.Boundary{Applied: true})
	testutil.FailErr(t, "enter untargeted worker stage", err)
	release1()
	if openCount != 0 {
		t.Fatalf("untargeted worker stage with scratch opened %d windows, want 0", openCount)
	}

	// Stage 2: later worker launch carrying an explicit target alongside scratch ->
	// MUST open the window with ONLY the explicit target (no scratch, no gap).
	targeted := tools.ToolContext{
		Source: tools.InvocationSource{SourceWorkspaceKind: api.SourceWorkspaceKindWorker, OutsideRoot: outsideRef},
		Host:   tools.InvocationHost{SessionScratchDir: scratchDir},
		Files: tools.InvocationFiles{
			GrantedWriteRoots:    []string{explicitDir, "/tmp"},
			ExplicitWriteTargets: []tools.ExplicitWriteTarget{{Path: explicitDir}},
		},
	}
	release2, err := window.enter(t.Context(), targeted, confine.Boundary{Applied: true})
	testutil.FailErr(t, "enter targeted worker stage", err)
	release2()
	window.settle(t.Context())
	if openCount != 1 {
		t.Fatalf("late targeted worker stage opened %d windows, want 1", openCount)
	}
	if len(openedSpecs) != 1 || !openedSpecs[0].Explicit || openedSpecs[0].Gap != "" {
		t.Fatalf("opened specs = %+v, want only 1 explicit non-gap target", openedSpecs)
	}
}

// Every external launch is reported, observed or not, so the receipt can state
// the file changes it does not list.
func TestProgramWindowReportsExternalLaunchesWhetherObservedOrNot(t *testing.T) {
	window := &programWindow{clock: commandprogram.SystemClock(), ready: make(chan struct{})}
	if window.launchedExternal() {
		t.Fatal("a window reported a launch before any")
	}
	release, err := window.enter(t.Context(), tools.ToolContext{}, confine.Boundary{Applied: true})
	testutil.FailErr(t, "enter unobserved launch", err)
	release()
	if !window.launchedExternal() {
		t.Fatal("an unobserved launch was not reported")
	}
	var absent *programWindow
	if absent.launchedExternal() {
		t.Fatal("a program without a window reported a launch")
	}
}

// A launch the window covers waits for a recorded start exactly when its
// boundary lets it write there, for as long as the program runs.
func TestOnlyLaunchesThatCanChangeCoveredFilesNeedARecordedStart(t *testing.T) {
	project, scratch := fspath.CanonicalPath(t.TempDir()), fspath.CanonicalPath(t.TempDir())
	window := &programWindow{
		due: true, clock: commandprogram.SystemClock(), ready: make(chan struct{}), roots: []string{project},
		open: func(context.Context, []sourceledger.OutsideRootSpec) commandWindow {
			return commandWindow{unrecorded: &sourceledger.StartNotRecordedError{Cause: errors.New("store failed")}}
		},
		unobservedFolders: func([]sourceledger.OutsideRootSpec) []api.CommandFolderCoverage {
			return []api.CommandFolderCoverage{{Folder: project, Coverage: api.SourceWindowCoverageNotObserved, Reason: api.SourceWindowGapBaselineIncomplete}}
		},
	}
	for _, tc := range []struct {
		name     string
		boundary confine.Boundary
		refused  bool
	}{
		{"writes the project", confine.Boundary{Applied: true, WriteRoots: []string{scratch, project}}, true},
		{"writes one folder of it", confine.Boundary{Applied: true, WriteRoots: []string{filepath.Join(project, "docs")}}, true},
		{"writes its parent", confine.Boundary{Applied: true, WriteRoots: []string{filepath.Dir(project)}}, true},
		{"unconfined", confine.Boundary{}, true},
		{"writes only its scratch", confine.Boundary{Applied: true, WriteRoots: []string{scratch}}, false},
		{"writes nothing", confine.Boundary{Applied: true}, false},
	} {
		release, err := window.enter(t.Context(), tools.ToolContext{}, tc.boundary)
		reject := toolrejection.AsToolReject(err)
		if refused := reject != nil && reject.Code == policycode.CommandStartNotRecorded; refused != tc.refused || (err == nil) == tc.refused {
			t.Fatalf("%s: enter = %v, want refused=%v", tc.name, err, tc.refused)
		}
		if release != nil {
			release()
		}
	}
	window.settle(t.Context())
	if fact := window.fact(); fact == nil || len(fact.Coverage) != 1 {
		t.Fatalf("fact = %+v, want the project not observed", fact)
	}
}
