package toolhost

import (
	"context"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sshproxy"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/gitcmd"
	"github.com/lycaon/lycaon/internal/tools/native/hostenv"
	"github.com/lycaon/lycaon/internal/tools/native/literal"
	"github.com/lycaon/lycaon/internal/tools/native/managedwrite"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
	"github.com/lycaon/lycaon/internal/tools/native/query"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/toolsecrets"
)

// programOwnerTools are the structured tools the command program owners share.
type programOwnerTools struct {
	http                  httpaction.Deps
	boundary              *sandbox.Boundary
	operations            mutation.Operations
	reviewRoot            mutation.RedirectRootReview
	reviewRead            mutation.RedirectReadReview
	catalog               *sourcecatalog.Catalog
	searchPlanMode        search.PlanMode
	searchStreamBytes     int64
	onPipelinePlan        func(commandprogram.TypedPipePlan)
	onBeforePreloadAccept func()
	// git is the Git owner; nil leaves git to its unsupported refusal.
	git *git.Manager
	// privateGit is the manager worker Git forms run their prepared views through.
	privateGit *privategit.Manager
	registry   *tools.DefaultRegistry
	// spills wraps each program's textutil spill storage when set.
	spills   func(textutil.SpillStorage) textutil.SpillStorage
	startSSH func(context.Context, sshproxy.DialFunc) (*gitexec.AgentSSH, error)
	clock    commandprogram.Clock
	// owed is what a session has not been shown; nil settles nothing by a read.
	owed OwedEnds
}

// forApprovedOutput is the call with what was approved for its output.
func forApprovedOutput(current *tools.ToolContext, target tools.CommandOutputTarget) tools.ToolContext {
	tc := *current
	tc.Files.ApprovedFileAccess, tc.Files.OutputApproval = target.Approved, target.Approval
	return tc
}

func directProgramOutputAdmission(current *tools.ToolContext) tools.CommandOutputAdmission {
	return tools.CommandOutputAdmission{Begin: func(_ context.Context, _ commandprogram.OutputDestination, target tools.CommandOutputTarget) (tools.CommandOutputWrite, error) {
		return tools.CommandOutputWrite{
			Publish: func(ctx context.Context, apply func(context.Context, tools.ToolContext) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error) {
				return apply(ctx, forApprovedOutput(current, target))
			},
			Abandon: func(context.Context, error) error { return nil },
		}, nil
	}}
}

// editedFileAdmission is directProgramOutputAdmission for a command that edits
// a file it read: a text that names secrets is released to the file first.
func editedFileAdmission(name string, current *tools.ToolContext) tools.CommandOutputAdmission {
	direct := directProgramOutputAdmission(current)
	begin := direct.Begin
	direct.Begin = func(ctx context.Context, destination commandprogram.OutputDestination, target tools.CommandOutputTarget) (tools.CommandOutputWrite, error) {
		write, err := begin(ctx, destination, target)
		write.PublishText = func(ctx context.Context, text tools.CommandOutputText, apply func(context.Context, tools.ToolContext, string) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error) {
			tc := forApprovedOutput(current, target)
			if tc.Effects.ResolveFileSecretWrite == nil {
				return commandprogram.OutputPublished{}, &toolrejection.ToolReject{Code: policycode.SecretReferenceUnavailable}
			}
			resolution, err := tc.Effects.ResolveFileSecretWrite(ctx, tc, tools.FileSecretWriteRequest{
				Command: name, TargetDisplayPath: target.DisplayPath, TargetAbsPath: target.Path, Text: &text,
			})
			if err != nil {
				return commandprogram.OutputPublished{}, err
			}
			defer resolution.Finish(ctx)
			resolved, err := resolution.Substitute(text.Text)
			if err != nil {
				resolution.Withhold(ctx)
				return commandprogram.OutputPublished{}, err
			}
			tc.Effects.Secrets = resolution
			tc.Invocation.Contract.SecretReferenceSurface = toolcontract.SecretSurfaceFile
			published, err := apply(secretcap.WithResolution(ctx, resolution), tc, resolved)
			if err != nil {
				err = toolsecrets.ReferenceEchoesInError(resolution, err)
				resolution.Withhold(ctx)
			}
			return published, err
		}
		return write, err
	}
	return direct
}

// compose builds the literal and mutation owners once and returns the
// per-program factory: one redirect owner per program.
//
//nolint:funlen // Single linear composition of all per-program native and builtin owners.
func (t programOwnerTools) compose(recorder *invocation.SQLRecorder) (func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error), error) {
	revisions := native.ExecutionRevisions{Boundary: t.boundary}
	if t.catalog != nil {
		revisions.Literals = t.catalog.Literals
	}
	literalOwners, err := literal.NewOwners(revisions, recorder)
	if err != nil {
		return nil, err
	}
	mutationOwners, err := mutation.NewOwners(revisions, recorder, t.operations)
	if err != nil {
		return nil, err
	}
	queryOwners, err := query.NewOwners(revisions, recorder, t.operations.Write)
	if err != nil {
		return nil, err
	}
	queryOwners.Clock, queryOwners.SecretMatcher = t.clock, t.http.SecretMatcher
	searchOwners, err := search.NewOwners(revisions, recorder, search.DeleteRemover{Delete: t.operations.Delete})
	if err != nil {
		return nil, err
	}
	searchOwners.Catalog = t.catalog
	searchOwners.PlanMode = t.searchPlanMode
	if t.searchStreamBytes > 0 {
		searchOwners.StreamBytes = t.searchStreamBytes
	}
	searchOwners.OnPipelinePlan = t.onPipelinePlan
	searchOwners.OnBeforePreloadAccept = t.onBeforePreloadAccept
	textOwners, err := textutil.NewOwners(revisions, recorder)
	if err != nil {
		return nil, err
	}
	textOwners.Write = t.operations.Write
	if textOwners.Regex, err = textsearch.NewPOSIXEngine(); err != nil {
		return nil, err
	}
	gitNative, err := t.gitOperation()
	if err != nil {
		return nil, err
	}
	hostUtilities, err := hostenv.NewOwners(hostos.Host{}, time.Now, t.boundary)
	if err != nil {
		return nil, err
	}
	const database, http, gitCommand = "sqlite3", "curl", "git"
	singletons := []string{database}
	if t.http.Boundary != nil {
		singletons = append(singletons, http)
	}
	if gitNative != nil {
		singletons = append(singletons, gitCommand)
	}
	literals, searches := literalOwners.Commands(), searchOwners.Commands()
	mutations, queries := mutationOwners.Commands(), queryOwners.Commands()
	var pathsText, streamText []string
	for _, name := range textOwners.Commands() {
		if textutil.PathUtility(name) {
			pathsText = append(pathsText, name)
		} else {
			streamText = append(streamText, name)
		}
	}
	if err := command.CheckCommandFamilies(hostUtilities.Commands(), streamText, pathsText, literals, searches, mutations, queries, singletons); err != nil {
		return nil, err
	}
	return func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		literalProgram := literalOwners.ForProgram(memory)
		searchProgram, queryProgram, mutationProgram, textProgram := *searchOwners, *queryOwners, *mutationOwners, *textOwners
		searchProgram.Revisions.Memory = memory
		searchProgram.Admission = admission
		queryProgram.Revisions.Memory = memory
		mutationProgram.Revisions.Memory = memory
		mutationProgram.Admission = admission
		mutationProgram.ManagedTemps = mutation.NewManagedTempTracker()
		mutationProgram.ReviewRead = t.reviewShellRead()
		textProgram.Revisions.Memory = memory
		literalOwners, searchOwners, queryOwners, mutationOwners, textOwners := literalProgram, &searchProgram, &queryProgram, &mutationProgram, &textProgram
		program := mutation.Program{Paths: paths}
		httpNative, err := t.httpOperation(mutationOwners)
		if err != nil {
			return command.ProgramOwners{}, err
		}
		baseSpills := &textutil.Spills{}
		var spills textutil.SpillStorage = baseSpills
		if t.spills != nil {
			spills = t.spills(spills)
		}
		searchOwners.Spills = spills
		searchOwners.FzfEffect = &search.HostFzfEffectPort{Cwd: tc.ActiveRootPath()}
		// The program's sqlite3 commands share one call, opened by the first.
		records := sync.OnceValue(func() *shell.RecordRequests {
			return tc.Host.RecordRequests.In(recordrelations.WriteContextForegroundSQLite).Begin(tc.Identity.ToolCallID)
		})
		owners := command.ProgramOwners{
			PublishDocument: mutationOwners.Operations.Write.PublishAccepted,
			DeclareLaunch:   mutationOwners.DeclareLaunchInputs,
			ReviewRead:      t.reviewShellRead(),
			SettleInvocation: func(ctx context.Context) error {
				settled, err := records().End(ctx)
				if err != nil {
					return projectpaths.DatabaseStop(shell.Kind(err), err, shell.Result{Records: settled})
				}
				return nil
			},
			Natives: map[string]command.NativeOperation{},
			Builtins: func(ports command.BuiltinPorts) (map[string]commandprogram.OperationDispatcher, func(), error) {
				builtinTC := ports.ToolContext
				builtinPub := &mutation.Publication{Owners: mutationOwners, Program: program, Tools: builtinTC, Direct: true, Admission: directProgramOutputAdmission(&builtinTC), ReviewRoot: t.reviewRoot, ReviewRead: t.reviewRead}
				text := textutil.Ports{ToolContext: ports.ToolContext, Memory: ports.Memory, Admission: ports.Admission, Publication: builtinPub, Spills: spills}
				release := func() { _ = baseSpills.Close() }
				builtins := hostUtilities.Builtins(ports.ToolContext, ports.Bindings)
				utilities := textOwners.Builtins(text)
				for _, name := range streamText {
					builtins[name] = utilities[name]
				}
				return builtins, release, nil
			},
			BindFileIO: func(frame *projectpaths.ProgramPaths, admit tools.CommandOutputAdmission) commandprogram.FileIO {
				publication := &mutation.Publication{Owners: mutationOwners, Program: mutation.Program{Paths: frame}, Tools: frame.ToolContext(), Admission: admit, ReviewRoot: t.reviewRoot, ReviewRead: t.reviewRead}
				return commandprogram.FileIO{Input: publication, Publication: publication, Sources: publication}
			},
		}
		// Every sqlite3 of one command shares it: what one read, none may save.
		owners.Natives[database] = databaseOperation(t.boundary, t.catalog, memory, paths, shell.NewCopyState(), records, t.owed)
		for _, name := range pathsText {
			owners.Natives[name] = command.NativeOperation{Tool: name, WritesReference: func(ctx context.Context, _ commandprogram.BoundArgv, argv commandprogram.Fields) bool {
				return textOwners.WritesReference(ctx, memory, argv)
			}, SelectMode: func(ctx context.Context, argv commandprogram.Fields) (string, bool) {
				return textOwners.SelectMode(ctx, memory, argv)
			}, Prepare: func(ctx context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				request.Invocation.Scope.Directory = frame.Cwd().DisplayPath
				currentTC := frame.ToolContext()
				publication := &mutation.Publication{Owners: mutationOwners, Program: mutation.Program{Paths: frame}, Tools: currentTC, Direct: true, Admission: editedFileAdmission(name, &currentTC)}
				ports := textutil.Ports{ToolContext: currentTC, Memory: memory, Admission: admission, Publication: publication, Spills: spills}
				prepared, err := textOwners.PrepareNative(ctx, frame, ports, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{
					Mode: prepared.Mode, Review: prepared.Review, Release: prepared.Close, DeferredSource: prepared.DeferredSource,
					RecordSourceRead: prepared.RecordSourceRead, ManagedWrite: prepared.ManagedWrite.ToToolRequest(), PlacesSecrets: prepared.PlacesSecrets, SecretWriteTools: prepared.SecretWriteTools(),
					Invoke: func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
						admittedPaths, err := frame.Rebind(ctx, admitted)
						if err != nil {
							return nativeutility.Settle(err, 0, false), err
						}
						currentTC = admitted
						publication.Program.Paths = admittedPaths
						publication.Tools = admitted
						ports.ToolContext = admitted
						return prepared.InvokeOwner(ctx, ports, streams)
					},
				}, nil
			}}
		}
		for _, name := range literals {
			tool, _ := literalOwners.Operation(name)
			owners.Natives[name] = command.NativeOperation{Tool: tool, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := literalOwners.Prepare(frame, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		for _, name := range searches {
			tool, _ := searchOwners.Operation(name)
			owners.Natives[name] = command.NativeOperation{Tool: tool, SelectMode: func(_ context.Context, argv commandprogram.Fields) (string, bool) {
				return searchOwners.SelectMode(argv)
			}, Prepare: func(ctx context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := searchOwners.Prepare(ctx, frame, dispatch, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Mode: prepared.Mode(), Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		for _, name := range mutations {
			tool, _ := mutationOwners.Operation(name)
			owners.Natives[name] = command.NativeOperation{Tool: tool, SelectMode: func(_ context.Context, argv commandprogram.Fields) (string, bool) {
				return mutationOwners.SelectMode(argv)
			}, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := mutationOwners.Prepare(mutation.Program{Paths: frame, Redirects: dispatch.Files().Publication}, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Mode: prepared.Mode, Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		for _, name := range queries {
			tool, _ := queryOwners.Operation(name)
			owners.Natives[name] = command.NativeOperation{Tool: tool, WritesReference: func(_ context.Context, bound commandprogram.BoundArgv, argv commandprogram.Fields) bool {
				return managedwrite.WritesReference(bound, argv)
			}, SelectMode: func(_ context.Context, argv commandprogram.Fields) (string, bool) {
				return queryOwners.SelectMode(argv)
			}, Prepare: func(ctx context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := queryOwners.Prepare(ctx, query.Program{Paths: frame}, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				denied, _ := prepared.ManagedWrite.LegacyDeniedTools()
				return command.NativePrepared{Mode: prepared.Mode, Review: prepared.Review, ManagedWrite: prepared.ManagedWrite.ToToolRequest(), SecretWriteTools: denied, PlacesSecrets: prepared.PlacesSecrets, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		if httpNative.Prepare != nil {
			owners.Natives[http] = httpNative
		}
		if gitNative != nil {
			owners.Natives[gitCommand] = gitNative(mutationOwners)
		}
		return owners, nil
	}, nil
}

// gitOperation serves the git umbrella command: each bound form keeps its
// structured Git tool's identity where one is registered, and otherwise runs
// as the catalog command's own read execution. Each program binds it to its
// own staged publication, which git apply shares with patch.
func (t programOwnerTools) gitOperation() (func(*mutation.Owners) command.NativeOperation, error) {
	if t.git == nil {
		return nil, nil
	}
	owners, err := gitcmd.NewOwners(t.git)
	if err != nil {
		return nil, err
	}
	owners.Boundary = t.boundary
	owners.PrivateGit = t.privateGit
	owners.Launch = command.BindAgentLaunch
	owners.StartSSH = t.startSSH
	owners.SecretAsk, owners.SecretMatcher = t.http.SecretAsk, t.http.SecretMatcher
	registered := func(tool string) bool {
		if tool == "" || t.registry == nil {
			return false
		}
		_, ok := t.registry.Operation(tool)
		return ok
	}
	var identities []string
	for _, name := range owners.Commands() {
		if tool := owners.Operation(name); registered(tool) {
			identities = append(identities, tool)
		}
	}
	return func(filesystem *mutation.Owners) command.NativeOperation {
		return command.NativeOperation{Tools: identities, DisallowGap: func(argv commandprogram.Fields) bool { return gitcmd.ValidateGlobalConfig(argv) != nil }, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := owners.PrepareGit(frame, filesystem, request)
			if err != nil {
				return command.NativePrepared{}, err
			}
			tool := prepared.Operation
			if !registered(tool) {
				tool = ""
			}
			// Every agent Git form runs under its own confined launch.
			return command.NativePrepared{Command: prepared.Command, Tool: tool, Mode: prepared.Mode, Review: prepared.Review, Invoke: prepared.InvokeOwner, LaunchesConfined: true}, nil
		}}
	}, nil
}

// reviewShellRead asks about a place that the shell looks at before a command
// runs. The program's later commands read what a yes opens.
func (t programOwnerTools) reviewShellRead() projectpaths.ReadReview {
	if t.reviewRead == nil {
		return nil
	}
	return func(ctx context.Context, tc tools.ToolContext, path string) (tools.ToolContext, error) {
		return t.reviewRead(ctx, tc, tools.RedirectRead{Operator: "ls", Path: path, Closed: true, ForProgram: true})
	}
}
