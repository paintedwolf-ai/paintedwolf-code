package toolhost

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sshproxy"
	reposurvey "github.com/lycaon/lycaon/internal/survey"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/gitcmd"
	"github.com/lycaon/lycaon/internal/tools/native/hostenv"
	"github.com/lycaon/lycaon/internal/tools/native/literal"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/native/query"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/native/survey"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// programOwnerTools are the structured tools the command program owners share.
type programOwnerTools struct {
	http       httpaction.Deps
	boundary   *sandbox.Boundary
	summarize  *survey.SummarizeTool
	repo       *reposurvey.RepoTool
	operations mutation.Operations
	reviewRoot mutation.RedirectRootReview
	reviewRead mutation.RedirectReadReview
	catalog    *sourcecatalog.Catalog
	// git is the Git owner; nil leaves git to its unsupported refusal.
	git *git.Manager
	// privateGit is the manager worker Git forms run their prepared views through.
	privateGit *privategit.Manager
	registry   *tools.DefaultRegistry
	// spills wraps each program's textutil spill storage when set.
	spills   func(textutil.SpillStorage) textutil.SpillStorage
	startSSH func(context.Context, sshproxy.DialFunc) (*gitexec.AgentSSH, error)
}

func directProgramOutputAdmission(current *tools.ToolContext) tools.CommandOutputAdmission {
	return tools.CommandOutputAdmission{Begin: func(context.Context, commandprogram.OutputDestination, tools.CommandOutputTarget) (tools.CommandOutputWrite, error) {
		return tools.CommandOutputWrite{
			Publish: func(ctx context.Context, apply func(context.Context, tools.ToolContext) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error) {
				return apply(ctx, *current)
			},
			Abandon: func(context.Context, error) error { return nil },
		}, nil
	}}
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
	literalOwners, err := literal.NewOwners(revisions, recorder, literal.DomainOwners{Summarize: t.summarize, Repo: t.repo})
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
	searchOwners, err := search.NewOwners(revisions, recorder, search.DeleteRemover{Delete: t.operations.Delete})
	if err != nil {
		return nil, err
	}
	searchOwners.Catalog = t.catalog
	textOwners, err := textutil.NewOwners(revisions, recorder)
	if err != nil {
		return nil, err
	}
	if textOwners.Regex, err = textsearch.NewPOSIXEngine(); err != nil {
		return nil, err
	}
	hostenvOwners, err := hostenv.NewOwners(hostos.Host{}, time.Now, t.boundary)

	if err != nil {
		return nil, err
	}
	gitNative, gitStageTools, err := t.gitOperation()
	if err != nil {
		return nil, err
	}
	stageTools, err := t.programStageTools(literalOwners, searchOwners, mutationOwners, queryOwners, textOwners, gitStageTools)
	if err != nil {
		return nil, err
	}
	if t.registry != nil {
		t.registry.SetProgramStageTools(stageTools)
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
		owners := command.ProgramOwners{
			PublishDocument: mutationOwners.Operations.Write.PublishAccepted,
			DeclareLaunch:   mutationOwners.DeclareLaunchInputs,
			Natives:         map[string]command.NativeOperation{},
			Publication: func(admit tools.CommandOutputAdmission) commandprogram.OutputPublication {
				return &mutation.Publication{Owners: mutationOwners, Program: program, Tools: tc, Admission: admit, ReviewRoot: t.reviewRoot, ReviewRead: t.reviewRead}
			},
			Input:   &mutation.Publication{Owners: mutationOwners, Program: program, Tools: tc, ReviewRead: t.reviewRead},
			Sources: &mutation.Publication{Owners: mutationOwners, Program: program, Tools: tc, ReviewRead: t.reviewRead},
			Builtins: func(ports command.BuiltinPorts) (map[string]commandprogram.OperationDispatcher, func(), error) {
				builtinTC := ports.ToolContext
				builtinPub := &mutation.Publication{Owners: mutationOwners, Program: program, Tools: builtinTC, Admission: directProgramOutputAdmission(&builtinTC), ReviewRoot: t.reviewRoot, ReviewRead: t.reviewRead}
				text := textutil.Ports{ToolContext: ports.ToolContext, Memory: ports.Memory, Admission: ports.Admission, Nested: ports.Nested, Publication: builtinPub, Spills: spills}
				release := func() { _ = baseSpills.Close() }
				builtins := textOwners.Builtins(text)
				var bound hostenv.NativeBindings
				if b, ok := ports.Nested.(hostenv.NativeBindings); ok {
					bound = b
				}
				for name, builtin := range hostenvOwners.Builtins(ports.ToolContext, ports.Nested, bound) {
					if _, taken := builtins[name]; !taken {
						builtins[name] = builtin
					}
				}
				return builtins, release, nil
			},
			Redirections: func(frame *projectpaths.ProgramPaths, admit tools.CommandOutputAdmission) (commandprogram.InputRedirection, commandprogram.OutputPublication) {
				publication := &mutation.Publication{Owners: mutationOwners, Program: mutation.Program{Paths: frame}, Tools: frame.ToolContext(), Admission: admit, ReviewRoot: t.reviewRoot, ReviewRead: t.reviewRead}
				return publication, publication
			},
		}
		for _, name := range textOwners.Commands() {
			if !textutil.PathUtility(name) {
				continue
			}
			owners.Natives[name] = command.NativeOperation{Tool: stageTools[name], ClosedForms: name == "sed", SelectMode: func(ctx context.Context, argv commandprogram.Fields) (string, bool) {
				return textOwners.SelectMode(ctx, memory, argv)
			}, Prepare: func(ctx context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				request.Invocation.Scope.Directory = frame.Cwd().DisplayPath
				currentTC := frame.ToolContext()
				publication := &mutation.Publication{Owners: mutationOwners, Program: mutation.Program{Paths: frame}, Tools: currentTC, Admission: directProgramOutputAdmission(&currentTC)}
				ports := textutil.Ports{ToolContext: currentTC, Memory: memory, Admission: admission, Publication: publication, Spills: spills}
				prepared, err := textOwners.PrepareNative(ctx, frame, ports, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{
					Mode: prepared.Mode, Review: prepared.Review, Release: prepared.Close, DeferredSource: prepared.DeferredSource,
					RecordSourceRead: prepared.RecordSourceRead,
					Invoke: func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
						admittedPaths, err := frame.Rebind(ctx, admitted)
						if err != nil {
							return toolcontract.ProducerResult{}, err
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
		for _, name := range literalOwners.Commands() {
			owners.Natives[name] = command.NativeOperation{Tool: stageTools[name], ClosedForms: literalOwners.ClosedForms(name), Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := literalOwners.Prepare(frame, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Review: prepared.Review, CheckAdmission: prepared.CheckAdmission, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		for _, name := range searchOwners.Commands() {
			owners.Natives[name] = command.NativeOperation{Tool: stageTools[name], SelectMode: func(_ context.Context, argv commandprogram.Fields) (string, bool) {
				return searchOwners.SelectMode(argv)
			}, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := searchOwners.Prepare(frame, dispatch, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Mode: search.EffectMode(prepared.Argv), Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		for _, name := range mutationOwners.Commands() {
			owners.Natives[name] = command.NativeOperation{Tool: stageTools[name], SelectMode: func(_ context.Context, argv commandprogram.Fields) (string, bool) {
				return mutationOwners.SelectMode(argv)
			}, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := mutationOwners.Prepare(mutation.Program{Paths: frame}, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Mode: prepared.Mode, Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		for _, name := range queryOwners.Commands() {
			owners.Natives[name] = command.NativeOperation{Tool: stageTools[name], SelectMode: func(_ context.Context, argv commandprogram.Fields) (string, bool) {
				return queryOwners.SelectMode(argv)
			}, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				//nolint:contextcheck // Query target preparation uses the bound ProgramPaths frame context.
				prepared, err := queryOwners.Prepare(query.Program{Paths: frame}, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Mode: prepared.Mode, Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		if httpNative.Prepare != nil {
			httpNative.Tool = stageTools["curl"]
			owners.Natives["curl"] = httpNative
		}
		if gitNative != nil {
			owners.Natives["git"] = gitNative(mutationOwners, stageTools)
		}
		return owners, nil
	}, nil
}

// gitOperation serves the git umbrella command: each bound form keeps its
// structured Git tool's identity where one is registered, and otherwise runs
// as the catalog command's own read execution. Each program binds it to its
// own staged publication, which git apply shares with patch. The returned
// table names each form's registered tool.
func (t programOwnerTools) gitOperation() (func(*mutation.Owners, map[string]string) command.NativeOperation, map[string]string, error) {
	if t.git == nil {
		return nil, nil, nil
	}
	owners, err := gitcmd.NewOwners(t.git)
	if err != nil {
		return nil, nil, err
	}
	owners.Boundary = t.boundary
	owners.PrivateGit = t.privateGit
	owners.Launch = command.BindAgentLaunch
	owners.StartSSH = t.startSSH
	owners.SecretAsk, owners.SecretMatcher = t.http.SecretAsk, t.http.SecretMatcher
	stageTools := map[string]string{}
	var identities []string
	for _, name := range owners.Commands() {
		tool := owners.Operation(name)
		if tool == "" || t.registry == nil {
			continue
		}
		if _, ok := t.registry.Operation(tool); !ok {
			continue
		}
		stageTools[name] = tool
		if !slices.Contains(identities, tool) {
			identities = append(identities, tool)
		}
	}
	return func(filesystem *mutation.Owners, stageTools map[string]string) command.NativeOperation {
		return command.NativeOperation{Tools: identities, DisallowGap: func(argv commandprogram.Fields) bool { return gitcmd.ValidateGlobalConfig(argv) != nil }, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			nested, _ := dispatch.(commandprogram.NestedCommand)
			prepared, err := owners.PrepareGit(frame, filesystem, nested, request)
			if err != nil {
				return command.NativePrepared{}, err
			}
			// Every agent Git form runs under its own confined launch.
			return command.NativePrepared{Command: prepared.Command, Tool: stageTools[prepared.Command], Mode: prepared.Mode, Review: prepared.Review, Invoke: prepared.InvokeOwner, LaunchesConfined: true}, nil
		}}
	}, stageTools, nil
}

// programStageTools is the one table of the tool each natively dispatched
// command is bound to. The registry publishes it to the pre-run review, and
// every program's natives bind the same entries.
func (t programOwnerTools) programStageTools(literalOwners *literal.Owners, searchOwners *search.Owners, mutationOwners *mutation.Owners, queryOwners *query.Owners, textOwners *textutil.Owners, gitStageTools map[string]string) (map[string]string, error) {
	stageTools := map[string]string{}
	for _, name := range textOwners.Commands() {
		if textutil.PathUtility(name) {
			stageTools[name] = name
		}
	}
	for _, name := range literalOwners.Commands() {
		stageTools[name], _ = literalOwners.Operation(name)
	}
	for _, name := range searchOwners.Commands() {
		stageTools[name], _ = searchOwners.Operation(name)
	}
	for _, name := range mutationOwners.Commands() {
		stageTools[name], _ = mutationOwners.Operation(name)
	}
	for _, name := range queryOwners.Commands() {
		stageTools[name], _ = queryOwners.Operation(name)
	}
	httpNative, err := t.httpOperation(mutationOwners)
	if err != nil {
		return nil, err
	}
	if httpNative.Prepare != nil {
		stageTools["curl"] = httpNative.Tool
	}
	maps.Copy(stageTools, gitStageTools)
	return stageTools, nil
}
