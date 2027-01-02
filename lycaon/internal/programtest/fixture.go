// Package programtest composes the command program entry over the real
// registry, executor, SQL receipts, process registry and supervisor for tests.
package programtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// Options select the fixture's session, process registry and native owners.
type Options struct {
	Session    string
	Background *bgprocess.Registry
	// Processes makes the process registry over the fixture's own store.
	Processes   func(*db.Store) *bgprocess.Registry
	Natives     func(dir string) map[string]command.NativeOperation
	Input       func(dir string) commandprogram.InputRedirection
	Sources     commandprogram.SourceCapture
	Publication func(dir string) commandprogram.OutputPublication
	Context     func(dir string, tc *tools.ToolContext)
	Owners      func(OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error)
	Tools       []string
	// Effects are the profile's command effects and tokens; zero allows every
	// token and every class but network egress.
	Effects toolcontract.CommandEffects
}

// OwnerPorts are the fixture's shared dependencies for composed owners.
type OwnerPorts struct {
	Dir      string
	Recorder *invocation.SQLRecorder
	Boundary *sandbox.Boundary
}

// Fixture is one composed program entry rooted at Dir.
type Fixture struct {
	Runtime     *command.ProgramRuntime
	Recorder    *invocation.SQLRecorder
	Database    *db.Store
	Session     string
	Dir         string
	ScratchDir  string
	OutputDir   string
	progress    *progresstest.Store
	Background  *bgprocess.Registry
	Boundary    *sandbox.Boundary
	Context     func(string, *tools.ToolContext)
	Configure   func(*tools.ToolContext)
	calls       int
	mu          sync.Mutex
	delivered   []evidence.Record
	completions map[string]bgprocess.Completion
}

type sessions struct{}

type sourceDeliveries struct{ fixture *Fixture }

func (sessions) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id, OwnerPersonID: "fixture-person"}, nil
}

func (s sourceDeliveries) CommitDeliveredSource(_ context.Context, _ string, observation evidence.DeliveredSourceObservation) (string, error) {
	s.fixture.mu.Lock()
	defer s.fixture.mu.Unlock()
	rec := observation.Record()
	s.fixture.delivered = append(s.fixture.delivered, rec)
	return fmt.Sprintf("read#%d", len(s.fixture.delivered)), nil
}

// DeliveredSources returns the sources of a file's confirmed deliveries, newest first.
func (f *Fixture) DeliveredSources(_ context.Context, _, _, path string) ([]toolcontract.SourcePin, error) {
	var pins []toolcontract.SourcePin
	for _, rec := range slices.Backward(f.Delivered()) {
		if rec.Path == path && rec.SourceDelivery != nil {
			pins = append(pins, rec.SourceDelivery.Source)
		}
	}
	return pins, nil
}

// DeliveredSourcePaths names the files in one folder with a confirmed delivery.
func (f *Fixture) DeliveredSourcePaths(_ context.Context, _, _, folder string) ([]string, error) {
	var paths []string
	for _, rec := range f.Delivered() {
		if rec.SourceDelivery != nil && (folder == "" || strings.HasPrefix(rec.Path, folder+"/")) && !slices.Contains(paths, rec.Path) {
			paths = append(paths, rec.Path)
		}
	}
	return paths, nil
}

// Delivered returns all confirmed source deliveries recorded in this fixture.
func (f *Fixture) Delivered() []evidence.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]evidence.Record(nil), f.delivered...)
}

type progressFacts struct{ store progress.Store }

func (p progressFacts) ProgramProgressState(ctx context.Context, id string) (progress.PrerequisiteState, error) {
	snap, err := p.store.Snapshot(ctx, id)
	if err != nil {
		return progress.PrerequisiteState{}, err
	}
	return progress.PrerequisiteState{
		SessionID:     id,
		RootSessionID: id,
		Missing:       snap.Missing(),
		OpenSteps:     snap.OpenStepCount(),
	}, nil
}

// hostEnvironment holds the process settings a fixture runs under.
var hostEnvironment = map[string]string{"LYCAON_BYPASS_APPROVALS": "0", "LYCAON_SANDBOX": "on", "LYCAON_SANDBOX_NETWORK": "deny"}

// SetHostEnvironment gives the whole test process the fixture's settings, so
// that tests with a fixture can run beside each other. TestMain calls it.
func SetHostEnvironment() {
	for name, value := range hostEnvironment {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}
}

// New composes the entry. Structured tools exist only as owner identities.
func New(t testing.TB, options Options) *Fixture {
	t.Helper()
	admissiontest.Enable(t)
	// The host installs the guidance renderer at startup; output notices need it.
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	for name, value := range hostEnvironment {
		if os.Getenv(name) != value {
			t.Setenv(name, value)
		}
	}
	dir := t.TempDir()
	database := testdbfixture.Open(t, "programs.db")
	session := options.Session
	if session == "" {
		session = "session-1"
	}
	testdbseed.InsertWorkflowRun(t, database, "run-"+session, session, testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(database)
	registry := tools.NewDefaultRegistry()
	for _, name := range append([]string{"write", "read"}, options.Tools...) {
		if _, exists := registry.Operation(name); exists {
			continue
		}
		if toolcontract.IsCommandOperation(name) {
			testutil.FailErr(t, "register "+name+" operation", registry.RegisterOperation(name))
			continue
		}
		testutil.FailErr(t, "register "+name+" owner", registry.Register(name, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return "", errors.New("structured tool is not exercised")
		}))
	}
	classes, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec)
	testutil.FailErr(t, "compile profile effects", err)
	profileTools := map[string]bool{"command": true}
	for _, name := range options.Tools {
		profileTools[name] = true
	}
	effects := options.Effects
	if effects == 0 {
		effects = classes | toolcontract.AllCommandTokens()
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{ID: "fixture", Tools: profileTools, CommandEffects: effects}})
	executor := toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), registry, "fixture")
	owner := progresstest.Over(database, progress.NewSQLStore(database))
	_, err = owner.Apply(context.Background(), session, progresstest.Edit{
		Replace: []progresstest.Item{{Label: "Run the fixture program", State: progress.ProgressStatePending}},
	}, progresstest.Turn{})
	testutil.FailErr(t, "set actual progress", err)
	var f *Fixture
	background := options.Background
	if options.Processes != nil {
		background = options.Processes(database)
	}
	if background == nil {
		background = bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
			Complete: func(_ context.Context, completion bgprocess.Completion) {
				f.recordCompletion(completion)
			},
		})
		background.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
		t.Cleanup(func() { _ = background.Lifecycle.Close(context.Background()) })
	}
	natives := map[string]command.NativeOperation{}
	if options.Natives != nil {
		natives = options.Natives(dir)
	}
	var input commandprogram.InputRedirection
	if options.Input != nil {
		input = options.Input(dir)
	}
	var publication commandprogram.OutputPublication
	if options.Publication != nil {
		publication = options.Publication(dir)
	}
	scratchDir := fspath.CanonicalPath(t.TempDir())
	if err := os.Mkdir(enginepaths.ProgramTempUnder(scratchDir), 0o700); err != nil {
		t.Fatalf("prepare program temp: %v", err)
	}
	f = &Fixture{Recorder: recorder, Database: database, Session: session, Dir: dir, ScratchDir: scratchDir, OutputDir: t.TempDir(), Background: background, Boundary: boundary, progress: owner}
	runtime := &command.ProgramRuntime{
		Executor: executor, Registry: registry, Recorder: recorder, Blobs: blobstore.Store{Root: t.TempDir()},
		Projector: captureprojection.New(&secretmatch.Matcher{}, nil), Boundary: boundary,
		Progress: progressFacts{owner}, Supervisor: &command.ProgramSupervisor{Interrupter: recorder, Background: background}, Evaluate: commandprogram.Evaluate,
		Sessions: sessions{}, Ports: hostprocess.New(),
		Provenance: store.NewSQL(database).Evidence, SourceObserver: sourceDeliveries{fixture: f},
		Owners: func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
			return command.ProgramOwners{Natives: natives, BindFileIO: func(*projectpaths.ProgramPaths, tools.CommandOutputAdmission) commandprogram.FileIO {
				return commandprogram.FileIO{Input: input, Sources: options.Sources, Publication: publication}
			}}, nil
		},
	}
	if options.Owners != nil {
		runtime.Owners = options.Owners(OwnerPorts{Dir: dir, Recorder: recorder, Boundary: boundary})
	}
	runtime.Supervisor.EndedJob = func(_ context.Context, _, handle string) (command.EndedJobReport, error) {
		completion, ok := f.Completion(handle)
		line := fmt.Sprintf("handle=%s exit_code=%d", handle, completion.ExitCode)
		return command.EndedJobReport{Report: line + "\ntail:\n" + completion.Tail[max(0, len(completion.Tail)-bgprocess.ReportedOutputBytes):], Line: line, WithOutput: ok}, nil
	}
	f.Runtime, f.Context = runtime, options.Context
	return f
}

// AttachLedger binds the fixture's root to a real source ledger, so programs
// run against the host's actual observation windows.
func (f *Fixture) AttachLedger(t testing.TB, timing sourceledger.Timing) *sourceledger.Store {
	t.Helper()
	_, err := f.Database.ExecContext(context.Background(), `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES ('r1', ?, ?, 'root', 1, ?, 'attached')`, testdbseed.DefaultProjectID, f.Dir, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert fixture root", err)
	ledger := sourceledger.New(f.Database, t.TempDir(), timing)
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		tc.Source.Commands = ledger.Commands
		tc.Source.Observations = ledger.Inventory
		if configure != nil {
			configure(tc)
		}
	}
	return ledger
}

// ClearProgress clears session progress rows observed by reached command writes.
func (f *Fixture) ClearProgress() error {
	return f.progress.Clear(context.Background(), f.Session)
}

// ReplaceProgress replaces session progress rows observed by reached command writes.
func (f *Fixture) ReplaceProgress(rows ...progresstest.Item) error {
	if len(rows) == 0 {
		return f.ClearProgress()
	}
	_, err := f.progress.Apply(context.Background(), f.Session, progresstest.Edit{Replace: rows}, progresstest.Turn{})
	return err
}

// Progress returns the session's current checklist content.
func (f *Fixture) Progress(t testing.TB, ctx context.Context) string {
	t.Helper()
	snapshot, err := f.progress.Snapshot(ctx, f.Session)
	testutil.FailErr(t, "read fixture progress", err)
	return snapshot.RenderMarkdown()
}

// ProgressStore returns the fixture's backing progress store.
func (f *Fixture) ProgressStore() *progresstest.Store { return f.progress }

// Call opens a real model receipt for one command call and runs the entry.
func (f *Fixture) Call(t testing.TB, ctx context.Context, source string) (string, error) {
	t.Helper()
	return f.CallArgs(t, ctx, map[string]any{"command": source})
}

// CallArgs runs one command call with the model's complete arguments.
func (f *Fixture) CallArgs(t testing.TB, ctx context.Context, args map[string]any) (string, error) {
	t.Helper()
	return f.Invoke(t, ctx, "command", args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Run(ctx, "command", args, tc)
	})
}

// Invoke opens the initiating tool's receipt and runs its handler.
func (f *Fixture) Invoke(t testing.TB, ctx context.Context, tool string, args map[string]any, handler tools.ToolHandler) (string, error) {
	t.Helper()
	f.calls++
	callID := fmt.Sprintf("model-call-%d", f.calls)
	contract, _ := toolcontract.Lookup(tool)
	//nolint:contextcheck // The test context keeps the initiating receipt available after execution cancellation.
	parent, err := f.Recorder.Begin(t.Context(), invocation.Start{ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session, ToolCallID: callID, ToolName: tool, Args: args, Contract: contract})
	testutil.FailErr(t, "begin model receipt", err)
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}}, ActiveRootID: "r1", SourceWorkspaceKind: api.SourceWorkspaceKindProject}}
	tc.Identity.Agent, tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.ToolCallID = "fixture", testdbseed.DefaultProjectID, f.Session, callID
	tc.Invocation = tools.RecordedInvocation(parent, f.Recorder, testdbseed.DefaultProjectID, f.Session, "", callID, tool, parent.ArgsDigest, contract)
	tc.Host.SessionScratchDir, tc.Host.SessionOutputDir = f.ScratchDir, f.OutputDir
	if f.Context != nil {
		f.Context(f.Dir, &tc)
	}
	if f.Configure != nil {
		f.Configure(&tc)
	}
	return handler(ctx, args, tc)
}

// Programs lists program receipt states in start order.
func (f *Fixture) Programs(t *testing.T) []string {
	t.Helper()
	rows, err := f.Database.QueryContext(t.Context(), `SELECT p.state FROM invocation_programs p ORDER BY p.started_at`)
	testutil.FailErr(t, "read programs", err)
	defer func() { testutil.FailErr(t, "close program receipt rows", rows.Close()) }()
	var out []string
	for rows.Next() {
		var state string
		testutil.FailErr(t, "scan program", rows.Scan(&state))
		out = append(out, state)
	}
	testutil.FailErr(t, "finish reading program receipt rows", rows.Err())
	return out
}

// Executions maps each child operation to its settled states in order.
func (f *Fixture) Executions(t *testing.T) map[string]string {
	t.Helper()
	rows, err := f.Database.QueryContext(t.Context(), `SELECT operation_id, state FROM invocation_program_executions ORDER BY ordinal`)
	testutil.FailErr(t, "read executions", err)
	defer func() { testutil.FailErr(t, "close program receipt rows", rows.Close()) }()
	out := map[string]string{}
	for rows.Next() {
		var operation, state string
		testutil.FailErr(t, "scan execution", rows.Scan(&operation, &state))
		out[operation] += state + ";"
	}
	testutil.FailErr(t, "finish reading program receipt rows", rows.Err())
	return out
}

// AwaitIdleWindow waits for a gap between launches. A parked program has already
// returned to its caller, so it passes nil for done.
func (f *Fixture) AwaitIdleWindow(t testing.TB, commands *sourceledger.Commands, done PendingCall) string {
	t.Helper()
	var id string
	done.waitFor(t, "command window goes idle", func() bool {
		windows := commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session)
		if len(windows) != 1 || windows[0].Active || windows[0].Closing {
			return false
		}
		if windows[0].Incomplete {
			t.Fatal("the pass that ends the command window failed, so the window claims nothing")
		}
		id = windows[0].ID
		return true
	})
	return id
}
