package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools/native/command/messagereads"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretmint"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolcommand"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
)

// ProgramRuntime holds the host services every command program composes.
// It is wired once; per-call state lives in programRun.
type ProgramRuntime struct {
	Executor      *toolexecution.Executor
	Registry      *tools.DefaultRegistry
	Recorder      *invocation.SQLRecorder
	Blobs         blobstore.Store
	Projector     *captureprojection.Projector
	Progress      toolexecution.ProgramProgressFacts
	ProgressStore progress.Store
	Supervisor    *ProgramSupervisor
	// Evaluate is the statement scheduler, commandprogram.Evaluate in production.
	Evaluate func(context.Context, commandsurface.ProgramSnapshot, commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error)
	Boundary *sandbox.Boundary
	// Sessions names the person who started the session; the program acts for them.
	Sessions   SessionOwners
	Provenance ProgramProvenance
	// SourceObserver confirms delivered source windows into the evidence ledger.
	SourceObserver invocation.ProgramSourceObserver
	// RecordSources finds the source locations that delivered record rows come from.
	RecordSources RecordSources
	// UnreadMessages finds the worker messages a program's output may complete.
	UnreadMessages messagereads.Unread
	// Owners composes one program's host owner set from its root directory frame.
	Owners func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (ProgramOwners, error)
	// Ports reads host listeners and their holders for lsof.
	Ports PortInventory
	// ExternalHidden refuses the explicit `external --` selector; native gap
	// launches still run and are recorded.
	ExternalHidden bool
	// Parking parks a call whose program waits; nil keeps every program in
	// the foreground.
	Parking tools.ProgramParking
	// ParkThreshold is how long a call holds its turn while its program waits;
	// zero means toolcontract.ProgramParkThreshold.
	ParkThreshold time.Duration
	// Clock times program waits; nil is the system clock.
	Clock commandprogram.Clock
	// SavesDuring tells the call which files others saved after the ordinal and
	// its programs took away. Nil tells nothing.
	SavesDuring func(ctx context.Context, tc tools.ToolContext, ordinal int64)
	// Effects records the file edits a program makes after its call returns.
	Effects      tools.ProgramEffectSink
	PostTool     func(ctx context.Context, sess *api.Session, tool string, args map[string]any, output string, doomCount int, raised guidance.ToolResultFacts) string
	PathRefusals PathRefusalReviewer
	// DeclaredCommand is the project's check, which verify runs by itself.
	DeclaredCommand DeclaredVerifyCommand
	CheckObserver   CheckObserver
	SourceRuns      SourceRunRecorder
	FailureTracker  *CommandFailureTracker
	DerivedWatches  DerivedWatchRegistrar
	// WatchBuiltins binds the watched questions of a call for `wait` and `subscribe`.
	WatchBuiltins func(tools.ToolContext) watchcommand.Port
	// BeforeWait refuses a wait for something of the host that a call may not
	// begin now.
	BeforeWait func(ctx context.Context, sessionID, callID string) error
	// MaxSleep returns how long a session lets a command wait; zero sets no limit.
	MaxSleep func(ctx context.Context, sessionID string) time.Duration
	// PortablePython executes managed pytest and markdown-it
	// command forms inside the curated Portable Python WASI image.
	PortablePython PythonRunner

	mu        sync.Mutex
	resources map[string]*sessionOutputResources
}

func (r *ProgramRuntime) clock() commandprogram.Clock {
	if r.Clock == nil {
		return commandprogram.SystemClock()
	}
	return r.Clock
}

func (r *ProgramRuntime) parkThreshold() time.Duration {
	if r.ParkThreshold <= 0 {
		return toolcontract.ProgramParkThreshold
	}
	return r.ParkThreshold

}

// SessionOwners reads the session whose owner a program acts for.
type SessionOwners interface {
	Get(context.Context, string) (*api.Session, error)
}

// programLaunch is what every external stage of a program starts from.
type programLaunch struct {
	boundary    *sandbox.Boundary
	environment []string
}

// programRun is one invocation's frozen frame, surface and ledger bindings.
type programRun struct {
	tool string
	// sessions reads the owning session, for Ask refusals that name its mode.
	sessions SessionOwners
	// drafts is the program's view of the person's unsaved documents.
	drafts          *tools.ProgramDrafts
	control         programControlDefinition
	publicationOnce sync.Once
	publicationErr  error
	publishDocument func(context.Context, tools.ToolContext, *toolcontract.ProgramMemory, tools.EditorDocumentPublication) (tools.EditorDocumentApplied, error)

	externalHidden bool
	pythonRunner   PythonRunner
	// retainOutput keeps one child stream in the program output store.
	retainOutput  func(ctx context.Context, executionID, stream string, data []byte, complete bool) error
	executor      *toolexecution.Executor
	registry      *tools.DefaultRegistry
	recorder      *invocation.SQLRecorder
	supervisor    *ProgramSupervisor
	progress      toolexecution.ProgramProgressFacts
	frame         toolexecution.ProgramFrame
	surface       toolexecution.ProgramSurface
	memory        *toolcontract.ProgramMemory
	capture       invocation.ProgramInputCapture
	tc            tools.ToolContext
	programOut    *tools.ToolInvocationOut
	root          toolcontract.OperationInvocation
	parentReceipt string
	source        string
	// reported is set when the program's result takes what the program did. A
	// job that ends later tells its own part.
	reported  atomic.Bool
	sourcesMu sync.RWMutex
	sources   map[string]string
	catalog   toolcontract.LanguageCatalog
	commands  map[string]toolcontract.CommandSpecification
	launch    programLaunch

	// envelope carries the call's launch transport flags (socks_proxy) to each launch.
	// Call-level capability_request declarations are reviewed once before the program starts.
	envelope            map[string]any
	marks               *commandprogram.SecretMarks
	requestedWriteRoots []string
	window              *programWindow
	custody             programCustodyReader
	provenance          programProvenanceState
}

// Run parses and validates the whole submitted program before any effect,
// freezes frame and surface, records the program, evaluates it under
// supervision, settles it and returns the bounded owner projection.
func (r *ProgramRuntime) Run(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) (string, error) {
	return r.run(ctx, tool, args, tc, nil)
}

// run is Run with variables that the host adds to the program's environment.
func (r *ProgramRuntime) run(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, environment []string) (string, error) {
	source, tc, err := validateProgramCall(tool, args, tc)
	if err != nil {
		return "", err
	}
	ctx = sandbox.WithSessionID(ctx, tc.Identity.SessionID)
	if r == nil || r.Executor == nil || r.Recorder == nil || r.Evaluate == nil || r.Supervisor == nil || r.Sessions == nil || r.Projector == nil || r.Provenance == nil || r.SourceObserver == nil {
		return "", fmt.Errorf("command program runtime is not configured")
	}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return "", err
	}
	callCtx := ctx
	ctx, call := r.newProgramCall(ctx)
	handedOff := false
	defer func() {
		if !handedOff {
			call.detach()
			call.end()
		}
	}()
	commands, err := compiledCommandIndex()
	if err != nil {
		return "", err
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return "", err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return "", err
	}
	parsed, snapshot, err := parseProgram(ctx, memory, tool, source)
	if err != nil {
		return "", err
	}
	// Open a socket scope for the whole program call so sockets captured during
	// the call-level capability review remain retained through every child step.
	ctx, programSocketScope := socketref.WithScope(ctx)
	// The plan and frame stay alive while & jobs still run under supervision;
	// they are released when the program settles.
	release := func() { programSocketScope.Close(); _ = snapshot.Close(); _ = parsed.Close() }
	defer func() {
		if !handedOff {
			release()
		}
	}()

	checks, err := checkBinder{tool: tool, tc: tc, rows: r.ProgressStore, observer: r.CheckObserver, project: r.DeclaredCommand}.bind(ctx, source, snapshot.Plan.Statements)
	if err != nil {
		return "", err
	}
	tc.Execution.VerificationCheck = tc.Execution.VerificationCheck || checks.runs()
	pendingBinding := checks.objectiveBinding(ctx, tool, tc)
	ctx, args, tc, requestedWriteRoots, err := admitProgramCall(ctx, r, tool, pendingBinding, args, tc)
	if err != nil {
		return "", err
	}
	tc.Host.OutputReleased = r.sessionResources(tc.Identity.SessionID).outputReleased
	marks := commandprogram.NewSecretMarks()
	tc.Effects.DerivedTexts = marks.Derived
	// What a wait shows and what rows do belong to the program's result, which
	// may come after its call's.
	programOut := newProgramInvocationOut(tc.Effects.Out)
	if into := tc.Host.RecordRequestsInto; into != nil {
		tc.Host.RecordRequests = into(programOut)
	}
	run := &programRun{tool: tool, marks: marks, launch: programLaunch{boundary: r.Boundary}, catalog: catalog, commands: commands, envelope: launchEnvelope(args), requestedWriteRoots: requestedWriteRoots, tc: tc, programOut: programOut, memory: memory, source: source, parentReceipt: tc.Invocation.ID, window: newProgramWindow(tc, CanonicalCommandKey(tc, args), r.clock())}
	paths, err := r.bindProgramFrame(ctx, run, args, snapshot.Plan.CatalogDigest)
	if err != nil {
		return "", err
	}
	assignObjectiveProgramID(pendingBinding, run.root.Identity.ProgramID)
	releasePlan := release
	release = func() { run.frame.Close(); releasePlan() }
	if strings.TrimSpace(tc.Host.SessionOutputDir) == "" {
		return "", toolrejection.RejectInvalidArguments(policycode.SessionOutputUnavailable, map[string]any{"path": "$output"})
	}
	ctx, owners, failureAttempt, err := bindProgramRunOwners(ctx, r, run, tc, args, paths, memory)
	if err != nil {
		return "", err
	}
	if err := r.bindProgramCapture(ctx, run); err != nil {
		return "", err
	}
	outputs, scope, screening := run.capture.Outputs, run.capture.Scope, run.capture.Screening
	jobs := r.Supervisor.Jobs(tc.Identity.SessionID, tc.Identity.ProjectID)
	resultTC := tc
	resultTC.Effects.Out = programOut
	ctx, err = jobs.BeginProgram(ctx, ProgramJobOrigin{
		Tool: run.tool, ToolCallID: tc.Identity.ToolCallID, RootSessionID: tc.ChatSessionID(),
		ToolContext: resultTC, reviewPathRefusals: r.PathRefusals,
		late: func(ctx context.Context) []api.ToolFeedback { return lateJobFeedback(ctx, r.Effects, run) },
	})
	if err != nil {
		return "", err
	}
	call.ctx = ctx
	dispatcher, releaseSurface, err := r.bindProgramSurface(ctx, run, owners, paths, resultTC)
	if err != nil {
		return "", err
	}
	if releaseSurface != nil {
		releaseBefore := release
		release = func() { releaseSurface(); releaseBefore() }
	}

	if err := beginProgramWithObjective(ctx, r, run, outputs, snapshot.Plan, scope, screening, pendingBinding); err != nil {
		return "", err
	}
	ctx = observeProgramActivities(ctx, r.Recorder, tc)
	stdout, stderr := r.newProgramStreams(ctx, run)
	releaseOutputs := release
	release = func() {
		_ = stdout.Close()
		_ = stderr.Close()
		if run.tc.Effects.Out != nil {
			_ = run.tc.Effects.Out.CloseChangedFilesSpool()
		}
		releaseOutputs()
	}
	run.launch.environment, err = programEnvironment(tc, environment...)
	if err != nil {
		return "", endUnstartedProgram(ctx, r, run, err)
	}
	secretBindings, secretBindingLoader := resolveSecretBindings(ctx, r.Executor, tc)
	ports := buildProgramEvaluationPorts(r.Supervisor, r.clock(), run, paths, dispatcher, memory, secretBindings, secretBindingLoader, tc, stdout, stderr)
	ports.Cwd, _ = args["cwd"].(string)
	callTC := tc
	run.isolateEvaluationEffects(programOut)
	run.tc.Effects.LeftOut = &tools.LeftOutRecord{}
	park := call.park
	ports.Waits = park
	sources := checks.readSources(tc)
	ports.Checks = checks.stated
	untilComplete, _ := args["until_complete"].(bool)
	handedOff = true
	return r.attend(callCtx, &programEvaluation{
		ctx: ctx, run: run, call: call, park: park, untilComplete: untilComplete, plan: snapshot.Plan, ports: ports, dispatcher: dispatcher,
		stdout: stdout, stderr: stderr, outputs: outputs, scope: scope,
		paths: paths, sources: sources, objectiveBinding: pendingBinding, checks: checks, failureAttempt: failureAttempt, settleInvocation: owners.SettleInvocation, release: release, callTC: callTC,
	})
}

func newProgramInvocationOut(parent *tools.ToolInvocationOut) *tools.ToolInvocationOut {
	out := &tools.ToolInvocationOut{}
	if parent != nil && parent.HasPendingLanding() {
		out.MarkPendingLanding()
	}
	return out
}

func validateProgramCall(tool string, args map[string]any, tc tools.ToolContext) (string, tools.ToolContext, error) {
	if tc.Source.AskMode {
		if reject := tools.AskModeCommandFieldReject(tool, args); reject != nil {
			return "", tc, reject
		}
		tc.Source.ReadOnly = true
	}
	source, _ := args["command"].(string)
	if source == "" {
		return "", tc, toolrejection.RejectInvalidArguments(policycode.CommandArgvRequired, map[string]any{"field": "command"})
	}
	return source, tc, nil
}

// isolateEvaluationEffects gives evaluation private effect accumulators; they
// are merged into the call when it returns, while a detached program's later
// file edits go to Effects.
func (r *programRun) isolateEvaluationEffects(out *tools.ToolInvocationOut) {
	r.tc.Effects.Out = out
	r.tc.Effects.GitNoRepository = &atomic.Bool{}
	r.tc.Effects.GrepStops = &tools.GrepStops{}
	r.tc.Effects.DatabaseLimits = &workspace.StatementLimits{}
}

func buildProgramEvaluationPorts(
	supervisor *ProgramSupervisor,
	clock commandprogram.Clock,
	run *programRun,
	paths *projectpaths.ProgramPaths,
	dispatcher *ProgramDispatcher,
	memory *toolcontract.ProgramMemory,
	secretBindings map[string]string,
	secretBindingLoader func() (map[string]string, error),
	tc tools.ToolContext,
	stdout, stderr io.Writer,
) commandprogram.EvaluationPorts {
	comparison := run.executor.CompareSecrets(tc, run.source)
	run.marks.CompareWith(comparison)
	return commandprogram.EvaluationPorts{
		Invocation: run.root, Dispatch: dispatcher, Refusals: dispatcher.reportRefusal, Binder: commandprogram.CatalogBinder{},
		SecretMarks: run.marks, SecretComparison: comparison,
		Executions: dispatcher, Supervision: runSupervision{ProgramSupervisor: supervisor, run: run},
		Memory:              memory,
		Clock:               clock,
		Source:              run.source,
		ResourceLimits:      confineLimits{},
		Environment:         run.launch.environment,
		SecretBindings:      secretBindings,
		SecretBindingLoader: secretBindingLoader,
		CredentialEnvKey:    defaultCredentialEnvKey,
		CredentialArgFlag:   defaultCredentialArgFlag,
		ScratchDir:          tc.Host.SessionScratchDir,
		Streams:             commandprogram.Streams{Input: commandprogram.NullInput(), Output: stdout, Error: stderr},
	}
}

var bundledCredentialInspector = sync.OnceValue(func() *secretmint.Inspector {
	ins, _ := secretmint.LoadBundled()
	return ins
})

func resolveSecretBindings(ctx context.Context, executor *toolexecution.Executor, tc tools.ToolContext) (map[string]string, func() (map[string]string, error)) {
	if snapshot, ok := toolexecution.SecretBindingsFrom(ctx); ok {
		return snapshot, nil
	}
	if loader, ok := toolexecution.SecretBindingLoaderFrom(ctx); ok {
		return nil, loader
	}
	if executor == nil || executor.Secrets == nil {
		return nil, nil
	}
	var (
		loadOnce sync.Once
		loaded   map[string]string
		loadErr  error
	)
	return nil, func() (map[string]string, error) {
		loadOnce.Do(func() {
			loaded, loadErr = executor.Secrets.SecretBindings(ctx, tc.Identity.ProjectID, tc.ChatSessionID())
		})
		return loaded, loadErr
	}
}

func defaultCredentialEnvKey(key string) bool {
	return bundledCredentialInspector().IsCredentialEnvKey(key)
}

func defaultCredentialArgFlag(name string) bool {
	return bundledCredentialInspector().IsCredentialFlag(name)
}

// bindProgramFrame resolves addressed roots and the session owner before
// freezing the initiating model call and its execution identity.
func (r *ProgramRuntime) bindProgramFrame(ctx context.Context, run *programRun, args map[string]any, catalogDigest string) (*projectpaths.ProgramPaths, error) {
	tc := run.tc
	cwd, _ := args["cwd"].(string)
	scratchOnly := tc.Files.ResolveProtectedAttachment != nil && len(tc.Source.Roots) == 0 &&
		tc.Source.WorkerBranchRoot == "" && tc.Host.SessionScratchDir != ""
	if scratchOnly && cwd == "" {
		cwd = "@scratch"
	}
	paths, err := projectpaths.NewProgramPaths(ctx, r.Boundary, tc, cwd)
	if err != nil {
		return nil, err
	}
	session, err := r.Sessions.Get(ctx, tc.Identity.SessionID)
	if err != nil {
		return nil, err
	}
	if session == nil || session.OwnerPersonID == "" {
		return nil, fmt.Errorf("command program requires the session owner")
	}
	branch, err := tc.SourceBranch(tc.Source.ActiveRootID)
	if err != nil {
		return nil, err
	}
	root := toolcontract.OperationInvocation{
		Kind: toolcontract.ProgramChildInvocation, Identity: toolcontract.ExecutionIdentity{ProgramID: uuid.NewString(), NodeID: "program", ExecutionID: uuid.NewString()},
		ActorID: session.OwnerPersonID, SessionID: tc.Identity.SessionID,
		Scope:        toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: tc.Identity.ProjectID, RootID: tc.Source.ActiveRootID, BranchID: branch.String(), Directory: cwd},
		SourceUnitID: commandprogram.SubmittedSourceUnit, Span: toolcontract.SourceSpan{Line: 1, Column: 1}, CatalogDigest: catalogDigest,
	}
	if scratchOnly || (len(tc.Source.Roots) == 0 && tc.Host.Databases != nil && tc.Source.WorkerBranchRoot == "") {
		root.Scope.RootID, root.Scope.BranchID = "", ""
		root.Scope.Directory = paths.Cwd().Abs
	}
	submitted := tc.Effects.RequestedArgs
	if submitted == nil {
		submitted = args
	}
	frame, err := toolexecution.FreezeProgramFrame(ctx, root, tc, toolexecution.ProgramModelInvocation{ToolName: run.tool, Arguments: submitted}, run.memory)
	if err != nil {
		return nil, err
	}
	run.root, run.frame = root, frame
	return paths, nil
}

// bindProgramCapture binds source and stream retention to the same program,
// memory pool and secret-screening scope.
func (r *ProgramRuntime) bindProgramCapture(ctx context.Context, run *programRun) error {
	tc, memory, root := run.tc, run.memory, run.root
	outputs, err := r.sessionOutputs(ctx, tc.Identity.SessionID, tc.Host.SessionOutputDir)
	if err != nil {
		return err
	}
	scope := captureprojection.Scope{ProjectID: tc.Identity.ProjectID, RootSessionID: tc.ChatSessionID(), SessionID: tc.Identity.SessionID}
	screening := captureprojection.StreamOptions{WorkingMemory: memory, Policy: secretmatch.StreamPolicy{Cut: false}, Bounds: secretmatch.StreamBounds{InputBytes: invocation.MaximumProgramInputBytes, OutputBytes: invocation.MaximumProgramInputBytes, MemoryBytes: secretmatch.StreamMemoryBytes, DetectorWork: secretmatch.StreamDetectorWork}}
	var retainSerial sync.Mutex
	run.retainOutput = func(ctx context.Context, executionID, stream string, data []byte, complete bool) error {
		if err := run.custodyError(); err != nil {
			return err
		}
		// Retentions serialize per run: each pass leases the zstd stream
		// reader's 32 MiB working window, and concurrent leases overflow the
		// program's working account before either publication finishes.
		retainSerial.Lock()
		defer retainSerial.Unlock()
		outputScreening := screening
		outputScreening.Policy = secretmatch.StreamPolicy{ManagedEchoes: true, Cut: !complete}
		spill, redacted, err := r.retainScreened(ctx, memory, executionID+":"+stream, data, true, scope, outputScreening)
		if err != nil {
			return err
		}
		output := invocation.RetainedOutput{ExecutionID: executionID, Stream: stream, Reference: invocation.ExecutionOutputReference(executionID, stream), Complete: complete && spill.Complete, Redacted: redacted}
		_, err = outputs.Attach(ctx, root.Identity.ProgramID, output, spill)
		return errors.Join(err, spill.Close())
	}
	run.tc.Effects.RetainGitTransport = func(ctx context.Context, obs confine.GitTransportObservation) error {
		if err := run.custodyError(); err != nil {
			return err
		}
		retainSerial.Lock()
		defer retainSerial.Unlock()
		err := outputs.AttachExecutionTransport(ctx, root.Identity.ProgramID, obs.ExecutionID, toWireExecutionTransport(obs))
		if err != nil {
			run.recordCustodyError(err)
		}
		return err
	}
	maximumNodes := 0
	for _, limit := range run.catalog.Language.Limits {
		if limit.ID == "expanded_fields" {
			maximumNodes = 10*int(limit.Maximum) + 64
		}
	}
	if maximumNodes == 0 {
		return fmt.Errorf("command catalog has no expanded-field bound")
	}
	run.capture = invocation.ProgramInputCapture{State: memory, Outputs: outputs, Projector: r.Projector, ProgramID: root.Identity.ProgramID, Scope: scope, Screening: screening, MaximumNodes: maximumNodes, MaximumDepth: 64}
	return nil
}

// bindProgramSurface composes the reached owners and freezes their operation
// surface before the program receipt begins. Its utility lease follows the run.
// bindProgramSurface binds the commands of a program. resultTC holds the result
// that shows what its waits print.
func (r *ProgramRuntime) bindProgramSurface(ctx context.Context, run *programRun, owners ProgramOwners, paths *projectpaths.ProgramPaths, resultTC tools.ToolContext) (*ProgramDispatcher, func(), error) {
	tc, memory := run.tc, run.memory
	external, err := run.externalDefinition()
	if err != nil {
		return nil, nil, err
	}
	var releaseSurface func()
	complete := false
	defer func() {
		if !complete && releaseSurface != nil {
			releaseSurface()
		}
	}()
	jobs := r.Supervisor.Jobs(tc.Identity.SessionID, tc.Identity.ProjectID)
	ports := sessionPorts{
		jobs: jobs, clock: r.clock(),
		listeners: listenerInspection{sessionID: tc.Identity.SessionID, jobs: jobs, ports: r.Ports},
		watches:   watchcommand.Builtins{Databases: watchcommand.ProgramDatabases(paths), Untrusted: MarkUntrustedOutput},
	}
	if r.WatchBuiltins != nil {
		ports.watches.Port = r.WatchBuiltins(resultTC)
	}
	if r.BeforeWait != nil {
		ports.watches.Before = func(ctx context.Context) error {
			return r.BeforeWait(ctx, tc.Identity.SessionID, tc.Identity.ToolCallID)
		}
	}
	if r.MaxSleep != nil {
		ports.maxSleep = func(ctx context.Context) time.Duration { return r.MaxSleep(ctx, tc.Identity.SessionID) }
	}
	builtins := make(map[string]commandprogram.OperationDispatcher, len(sessionBuiltins)+32)
	for name, bind := range sessionBuiltins {
		builtins[name] = bind(ports, run.commands[name])
	}
	natives := make(map[string]NativeOperation, len(sessionNatives)+len(owners.Natives))
	for name, bind := range sessionNatives {
		native := bind(run, ports, run.commands[name])
		// Bind catalog operations under the same identity as preflight so
		// the reached stage keeps both the decision and its reviewed inputs.
		tool, err := commandprogram.StageTool(name)
		if err != nil {
			return nil, nil, err
		}
		if native.Tool == "" && tool != "" {
			native.Tool = r.Registry.ProgramStageTool(tool, name)
		}
		natives[name] = native
	}
	for name, native := range owners.Natives {
		if _, taken := natives[name]; taken || builtins[name] != nil {
			return nil, nil, duplicateCommand(name)
		}
		natives[name] = native
	}
	dispatcher := newProgramDispatcher(run, builtins, natives, paths, owners)
	toolexecution.StartProgramIn(ctx, paths.Directory())
	if owners.Builtins != nil {
		utilities, releaseUtilities, err := owners.Builtins(BuiltinPorts{Bindings: dispatcher, ToolContext: tc, Memory: memory, Admission: r.sessionResources(tc.Identity.SessionID)})
		releaseSurface = releaseUtilities
		if err != nil {
			return nil, nil, err
		}
		for name, builtin := range utilities {
			if _, taken := natives[name]; taken || builtins[name] != nil {
				return nil, nil, duplicateCommand(name)
			}
			builtins[name] = builtin
		}
	}
	active, err := offeredOperations(r.Registry, run, external, builtins, natives)
	if err != nil {
		return nil, nil, err
	}
	surface, err := r.Executor.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{
		ProfileID: tc.ProfileID(), SurfaceID: tc.Turn.TurnSurfaceID, WorkflowPhase: tc.Turn.WorkflowPhase, LaterPhaseSurfaces: tc.Turn.LaterPhaseSurfaces, ProjectID: tc.Identity.ProjectID, ProjectDir: tc.ActiveRootPath(),
		RecordsDatabase: tc.Host.Databases.RecordsOperand(), RootDatabases: tc.Host.Databases.RootOperands(), RecordTopology: recordaccess.Topology(tc), RecordWriteMode: recordrelations.WriteModeFor(tc.Source.AskMode),
	}, active)
	if err != nil {
		return nil, nil, err
	}

	run.surface = surface
	if tc.Source.AskMode {
		run.surface = surface.ReadOnly()
	}
	complete = true
	return dispatcher, releaseSurface, nil
}

// offeredOperations lists what the program may run, each once: its own shell and
// file publication, the tools behind its commands and the catalog's commands. It
// also records in run which command names are there and which tools are taken.
func offeredOperations(registry *tools.DefaultRegistry, run *programRun, external toolcontract.OperationDefinition, builtins map[string]commandprogram.OperationDispatcher, natives map[string]NativeOperation) ([]toolcontract.OperationDefinition, error) {
	active := make([]toolcontract.OperationDefinition, 0, len(natives)+len(run.catalog.Commands)+2)
	active = append(active, external)
	if write, ok := registry.Operation(programPublicationTool); ok {
		active = append(active, offeredProgramDefinition(programPublicationTool, write.Operation, nil))
	}
	seen := make(map[string]bool, len(natives)+4)
	seen[external.ReadOnlyFacts().Identity] = true
	seen[programPublicationTool] = true
	addActiveTool := func(tool string, secretSlots []string) error {
		if tool == "" || seen[tool] {
			return nil
		}
		seen[tool] = true
		if definition, ok := registry.Operation(tool); ok {
			active = append(active, offeredProgramDefinition(tool, definition.Operation, secretSlots))
		} else if spec, ok := run.catalogCommand(tool); ok {
			definition, err := toolcontract.CatalogCommandOperation(spec, run.catalog.Language.Limits)
			if err != nil {
				return err
			}
			active = append(active, definition)
		}
		return nil
	}
	for _, operation := range natives {
		if err := addActiveTool(operation.Tool, operation.SecretSlots); err != nil {
			return nil, err
		}
		for _, tool := range operation.Tools {
			if err := addActiveTool(tool, operation.SecretSlots); err != nil {
				return nil, err
			}
		}
	}
	run.control.available = map[string]bool{}
	for name := range builtins {
		run.control.available[name] = true
	}
	for _, spec := range run.catalog.Commands {
		if spec.PathFrame != "" {
			run.control.available[spec.Name] = true
		}
	}
	for name := range natives {
		run.control.available[name] = true
	}
	run.control.taken = seen
	definitions, err := run.controlDefinitions()
	if err != nil {
		return nil, err
	}
	for _, spec := range run.catalog.Commands {
		if spec.PathFrame != toolcontract.PathFrameReviewed {
			continue
		}
		definition, err := toolcontract.CatalogCommandOperation(spec, run.catalog.Language.Limits)
		if err != nil {
			return nil, err
		}
		definitions[spec.Name] = definition
	}
	hostCommands := make([]string, 0, len(definitions))
	for name := range definitions {
		hostCommands = append(hostCommands, name)
	}
	slices.Sort(hostCommands)
	for _, name := range hostCommands {
		active = append(active, definitions[name])
	}
	return active, nil
}

// parseProgram validates the entire unit; an excluded construct anywhere
// refuses before the first statement could run.
func parseProgram(ctx context.Context, memory *toolcontract.ProgramMemory, tool, source string) (*commandsurface.ParsedProgram, *commandsurface.ProgramSnapshotLease, error) {
	parsed, err := commandsurface.ParseAdmitted(ctx, memory, []byte(source), commandsurface.ParseOptions{})
	if err != nil {
		if reject := toolcommand.ProgramSyntaxObservation(tool, err); reject != nil {
			return nil, nil, reject
		}
		return nil, nil, err
	}
	snapshot, err := parsed.SnapshotWithMemory(ctx, memory)
	if err != nil {
		_ = parsed.Close()
		return nil, nil, err
	}
	return parsed, snapshot, nil
}

func admitProgramCall(
	ctx context.Context,
	r *ProgramRuntime,
	tool string,
	binding *invocation.ProgramObjectiveBinding,
	args map[string]any,
	tc tools.ToolContext,
) (context.Context, map[string]any, tools.ToolContext, []string, error) {
	ctx, args, tc, requestedWriteRoots, err := prepareProgramCallCapabilities(ctx, r.Executor, tool, args, tc)
	if err != nil {
		settler := objective.Settler{Recorder: r.Recorder, ProgressStore: r.ProgressStore}
		return ctx, args, tc, nil, settler.RecordToolReject(ctx, binding, tc, err)
	}
	return ctx, args, tc, requestedWriteRoots, nil
}

func assignObjectiveProgramID(binding *invocation.ProgramObjectiveBinding, programID string) {
	if binding != nil {
		binding.ProgramID = programID
	}
}

func beginProgramWithObjective(
	ctx context.Context,
	r *ProgramRuntime,
	run *programRun,
	outputs *invocation.ProgramOutputRetention,
	plan commandsurface.ProgramSnapshot,
	scope captureprojection.Scope,
	screening captureprojection.StreamOptions,
	binding *invocation.ProgramObjectiveBinding,
) error {
	if err := r.beginProgram(ctx, run, outputs, plan, scope, screening); err != nil {
		return err
	}
	if err := (objective.Settler{Recorder: r.Recorder}).RecordBinding(ctx, binding); err != nil {
		return endUnstartedProgram(ctx, r, run, err)
	}
	return nil
}

// endUnstartedProgram settles a recorded program row and abandons its
// publication when startup fails before evaluation begins.
func endUnstartedProgram(ctx context.Context, r *ProgramRuntime, run *programRun, cause error) error {
	cleanCtx := context.WithoutCancel(ctx)
	var interruptErr error
	if r != nil && r.Recorder != nil && run != nil {
		detailRef := invocation.ProgramSourceReference(run.root.Identity.ProgramID)
		interruptErr = r.Recorder.InterruptProgram(cleanCtx, run.tc.Identity.SessionID, run.root.Identity.ProgramID, detailRef)
	}
	return errors.Join(cause, interruptErr, abandonProgramPublication(cleanCtx, r, run))
}

func abandonProgramPublication(ctx context.Context, r *ProgramRuntime, run *programRun) error {
	if r == nil || r.Provenance == nil || run == nil {
		return nil
	}
	return r.Provenance.AbandonProgramPublication(ctx, run.tc.Identity.SessionID, run.root.Identity.ProgramID)
}

func (r *ProgramRuntime) beginProgram(ctx context.Context, run *programRun, outputs *invocation.ProgramOutputRetention, plan commandsurface.ProgramSnapshot, scope captureprojection.Scope, screening captureprojection.StreamOptions) error {
	sourceRef := invocation.ProgramSourceReference(run.root.Identity.ProgramID)
	var nodes []toolcontract.ProgramNode
	for _, location := range commandsurface.ExecutionLocations(plan.Statements) {
		nodes = append(nodes, toolcontract.ProgramNode{ID: string(location.ID), SourceUnitID: commandprogram.SubmittedSourceUnit, Span: location.Span})
	}
	spill, redacted, err := r.retainScreened(ctx, run.memory, run.root.Identity.ProgramID, []byte(run.source), false, scope, screening)
	if err != nil {
		return err
	}
	start := toolcontract.ProgramStart{
		Version:       toolcontract.ProgramVersion{ProgramID: run.root.Identity.ProgramID, ParentReceiptID: run.parentReceipt, RootExecutionID: run.root.Identity.ExecutionID, LanguageVersion: plan.Version, CatalogDigest: plan.CatalogDigest, SourceUnitID: commandprogram.SubmittedSourceUnit, SourceDigest: plan.SourceDigest, SourceReference: sourceRef},
		PlanReference: sourceRef, SourceExact: !redacted, SyntaxValidated: true,
		Sources: []toolcontract.ProgramSource{{UnitID: commandprogram.SubmittedSourceUnit, Pin: toolcontract.SourcePin{SourceID: commandprogram.SubmittedSourceUnit, Revision: plan.SourceDigest, Representation: toolcontract.UTF8SourceBytes, SHA256: plan.SourceDigest, EndByte: int64(len(run.source))}, DetailReference: sourceRef}},
		Nodes:   nodes,
	}
	if err := errors.Join(outputs.BeginProgram(ctx, start, spill, redacted), spill.Close()); err != nil {
		return err
	}
	if err := r.Provenance.BeginProgramPublication(ctx, run.tc.Identity.SessionID, run.root.Identity.ProgramID); err != nil {
		return endUnstartedProgram(ctx, r, run, err)
	}
	return nil
}

func (r *ProgramRuntime) retainScreened(ctx context.Context, memory *toolcontract.ProgramMemory, claim string, content []byte, published bool, scope captureprojection.Scope, screening captureprojection.StreamOptions) (*tooloutput.StreamSpill, bool, error) {
	var screened bytes.Buffer
	metadata, err := r.Projector.ScreenStream(ctx, scope, "capture.native", bytes.NewReader(content), &screened, screening)
	if err != nil {
		return nil, false, err
	}
	spill, err := tooloutput.RetainScreenedStream(ctx, tooloutput.ScreenedReader(io.NopCloser(bytes.NewReader(screened.Bytes()))), tooloutput.StreamSpillOptions{
		Store: r.Recorder.ProgramBlobStore(ctx, r.Blobs), ClaimID: claim, MaximumBytes: 1 << 20, PreviewBytes: 4 << 10, Published: published, Admission: r.sessionResources(scope.SessionID), WorkingMemory: memory, RetainedState: r.sessionResources(scope.SessionID),
	})
	if err != nil {
		return nil, false, err
	}
	return spill, metadata.Redacted, nil
}

// settleProgram records how the program ended and returns what it recorded.
func settleProgram(ctx context.Context, recorder *invocation.SQLRecorder, run *programRun, result toolcontract.ProducerResult, evaluated commandprogram.ProgramOutcome, stopped bool) (toolcontract.ProgramSettlement, error) {
	settlement := foregroundSettlement(run, result, evaluated, stopped)
	return settlement, recorder.SettleProgram(context.WithoutCancel(ctx), run.root.Identity.ProgramID, settlement)
}

// foregroundSettlement is the evaluator's aggregate; a supervisor stop or loss
// overrides it with the interruption RunProgram reported.
func foregroundSettlement(run *programRun, result toolcontract.ProducerResult, evaluated commandprogram.ProgramOutcome, stopped bool) toolcontract.ProgramSettlement {
	settlement := evaluated.Settlement(invocation.ProgramSourceReference(run.root.Identity.ProgramID))
	settlement.Status = &result.Status
	if stopped || result.Terminal == toolcontract.ProducerInterrupted {
		status := 130
		settlement.State, settlement.Status, settlement.StopCode = api.CommandProgramStateInterrupted, &status, policycode.ToolOwnerInterrupted.String()
	}
	return settlement
}

// evaluatedResult is the aggregate utility outcome of an evaluated program.
func evaluatedResult(outcome commandprogram.ProgramOutcome) toolcontract.ProducerResult {
	if outcome.Stop != nil {
		return outcome.Stop.Result
	}
	result := toolcontract.ProducerResult{Status: outcome.Status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: outcome.Status == 0, EffectCertainty: toolcontract.EffectUnknown}
	if outcome.Comparison {
		result.PublicationEligible = true
		result.PublicationBasis = toolcontract.NativeComparisonPublication
	}
	return result
}

func (r *ProgramRuntime) sessionOutputs(ctx context.Context, sessionID, outputDir string) (*invocation.ProgramOutputRetention, error) {
	resources := r.sessionResources(sessionID)
	resources.connectMu.Lock()
	defer resources.connectMu.Unlock()
	if resources.outputs != nil {
		return resources.outputs, nil
	}
	outputs, err := invocation.NewProgramOutputRetention(ctx, r.Recorder, r.Blobs, sessionID, outputDir, resources)
	if err != nil {
		return nil, err
	}
	if err := resources.space.Connect(ctx, outputs.Remove); err != nil {
		return nil, err
	}
	resources.outputs = outputs
	return outputs, nil
}

// boundedBuffer keeps the first limit bytes and records truncation; the
// producer is never blocked or failed by a full display buffer.
type boundedBuffer struct {
	mu        sync.Mutex
	limit     int
	data      []byte
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	room := b.limit - len(b.data)
	if room < len(p) {
		b.truncated = true
		if room > 0 {
			b.data = append(b.data, p[:room]...)
		}
		return len(p), nil
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *boundedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.data...)
}

var compiledCommandIndex = sync.OnceValues(func() (map[string]toolcontract.CommandSpecification, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	return commandIndex(catalog), nil
})

var compiledExternalDefinition = sync.OnceValues(func() (toolcontract.OperationDefinition, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return toolcontract.OperationDefinition{}, err
	}
	commands, err := compiledCommandIndex()
	if err != nil {
		return toolcontract.OperationDefinition{}, err
	}
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		return toolcontract.OperationDefinition{}, fmt.Errorf("command contract missing")
	}
	// The command field is a review projection; launch uses only typed values.
	contract.SecretReferenceArgs = []string{"command", "argument_values", "environment_values"}
	return toolcontract.NewOperationDefinition(toolcontract.OperationFacts{
		Identity: "command", Version: 2, Contract: contract, Arguments: json.RawMessage(`{"type":"object"}`),
		Commands: []toolcontract.CommandSpecification{commands[toolcontract.ExternalLaunchForm()]}, Resources: catalog.Language.Limits,
		ProgressGate: toolcontract.ProgressExistingAdmission, RejectionContract: "command",
		Streams: toolcontract.StreamContract{Input: "exact process stdin bytes", Output: "exact process stdout bytes", Error: "process stderr; typed host refusals", Statuses: map[int]string{0: "process exit status"}},
	})
})

// externalDefinition is the command tool's operation for confined launches:
// the existing command review, detection and policy admit each launch.
func (r *programRun) externalDefinition() (toolcontract.OperationDefinition, error) {
	return compiledExternalDefinition()
}

// launchCapabilityFields are the call's transport flags carried to each launch.
// Call-level capability_request declarations are reviewed once before the
// program starts; each step's boundary receives the approved grants.
var launchCapabilityFields = []string{"socks_proxy"}

// prepareProgramCallCapabilities reviews call-level capability requests once
// before the program starts and returns any declared write roots for output views.
func prepareProgramCallCapabilities(
	ctx context.Context,
	executor *toolexecution.Executor,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
) (context.Context, map[string]any, tools.ToolContext, []string, error) {
	ctx, args, tc, err := executor.ReviewProgramCallCapabilities(ctx, tool, tc.ProfileID(), args, tc)
	if err != nil {
		return ctx, nil, tc, nil, err
	}
	var requestedWriteRoots []string
	if req, reject := capabilityrequest.ParseCapabilityRequest(args); reject == nil && req != nil {
		requestedWriteRoots = append([]string(nil), req.WriteRoots...)
	}
	return ctx, args, tc, requestedWriteRoots, nil
}

func launchEnvelope(args map[string]any) map[string]any {
	envelope := map[string]any{}
	for _, field := range launchCapabilityFields {
		if value, ok := args[field]; ok {
			envelope[field] = value
		}
	}
	return envelope
}

// nativeArguments builds the bound native operation's arguments without copying
// the call's capability_request onto each step. Auto-detected foreign loopback
// ports still request loopback_connect when not already granted at the call level.
func (r *programRun) nativeArguments(base map[string]any, contract toolcontract.Contract, loopbackPorts []uint16) map[string]any {
	arguments := make(map[string]any, len(base)+1)
	for k, v := range base {
		arguments[k] = v
	}
	foreignPorts := make([]uint16, 0, len(loopbackPorts))
	for _, port := range loopbackPorts {
		if slices.Contains(r.tc.Local.OwnedLoopbackPorts, port) {
			continue
		}
		if r.tc.Local.LoopbackConnectGranted && (len(r.tc.Local.LoopbackConnectPorts) == 0 || slices.Contains(r.tc.Local.LoopbackConnectPorts, port)) {
			continue
		}
		foreignPorts = append(foreignPorts, port)
	}
	if len(foreignPorts) > 0 && contract.Supports(toolcontract.CapabilityLoopbackConnect) {
		request, _ := arguments["capability_request"].(map[string]any)
		if request == nil {
			request = map[string]any{}
			arguments["capability_request"] = request
		}
		if _, explicit := request["loopback_connect"]; !explicit {
			ports := make([]any, len(foreignPorts))
			for i, port := range foreignPorts {
				ports[i] = int(port)
			}
			request["loopback_connect"] = map[string]any{"ports": ports}
		}
	}
	return arguments
}

func (r *programRun) sourceText(unitID string) string {
	if unitID == "" || unitID == commandprogram.SubmittedSourceUnit {
		return r.source
	}
	r.sourcesMu.RLock()
	defer r.sourcesMu.RUnlock()
	if s, ok := r.sources[unitID]; ok {
		return s
	}
	return r.source
}

func (r *programRun) setSourceText(unitID, text string) {
	if unitID == "" {
		return
	}
	r.sourcesMu.Lock()
	if r.sources == nil {
		r.sources = map[string]string{}
	}
	r.sources[unitID] = text
	r.sourcesMu.Unlock()
}
