// Package gitcmd is the command frontend for Git. Read commands run the
// bundled Git through the Git owner's hermetic read door and stream Git's own
// output and status; mutation and network commands translate catalog-bound
// argv into shared Git owner requests with host review, confinement, and
// remote host gating.
package gitcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sshproxy"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Backend is the Git owner's read, mutation, worktree and network surface.
type Backend interface {
	git.GitManager
	InitCommand(ctx context.Context, dir, target string, config, options []string, stdout io.Writer) ([]byte, int, error)
	NetworkCommand(ctx context.Context, dir string, args []string, stdout io.Writer) ([]byte, int, error)
	AddWorktree(ctx context.Context, toplevel, path, branch, baseRef string) error
	RemoveWorktree(ctx context.Context, toplevel, path string) error
	PruneWorktrees(ctx context.Context, toplevel string) error
}

// readForms are the catalog read commands and their operand rules.
var readForms = map[string]operandRule{
	"git status": anyOperands, "git diff": anyOperands, "git log": anyOperands, "git show": anyOperands,
	"git blame": blameOperands, "git branch": anyOperands, "git tag": tagOperands, "git rev-parse": anyOperands,
	"git rev-list": revListOperands, "git merge-base": mergeBaseOperands, "git remote": remoteOperands,
	"git config": configOperands, "git stash list": noOperands, "git worktree list": noOperands, "git ls-files": anyOperands,
	"git grep": grepOperands, "git describe": anyOperands, "git reflog": reflogOperands, "git shortlog": anyOperands,
	"git ls-tree": lsTreeOperands, "git cat-file": catFileOperands, "git show-ref": anyOperands, "git for-each-ref": anyOperands,
}

// Owners holds the Git read, mutation and network frontends.
type Owners struct {
	Git        Backend
	Boundary   *sandbox.Boundary
	PrivateGit *privategit.Manager
	// Launch admits the confined launch every Git process of one command runs
	// under. Without it no Git command runs.
	Launch   AgentLaunch
	StartSSH func(context.Context, sshproxy.DialFunc) (*gitexec.AgentSSH, error)
	// SecretAsk and SecretMatcher review each saved credential before it
	// leaves for its recipient. Without them no saved credential is used.
	SecretAsk     secretmatch.AskFunc
	SecretMatcher *secretmatch.Matcher

	catalog toolcontract.LanguageCatalog
	specs   map[string]toolcontract.CommandSpecification
	ops     map[string]string
	// limitOverride narrows catalog limits for bounded fixtures.
	limitOverride map[string]int64

	mu     sync.Mutex
	staged map[string]map[string]bool
}

// networkForms contact remotes; their Git gets a credential service scoped to
// the recipients the command is admitted to contact.
var networkForms = map[string]bool{"git fetch": true, "git push": true, "git pull": true, "git clone": true, "git ls-remote": true}

// targetForms create or remove a directory that may lie outside the attached
// roots.
var targetForms = map[string]bool{"git init": true, "git worktree": true}

// bindTargetLaunch binds the command's confined launch once written, the
// bound directories it creates or removes, may be written. done settles the
// launch with whether Git failed.
func bindTargetLaunch(ctx context.Context, p Prepared, tc tools.ToolContext, written ...string) (context.Context, func(failed bool), error) {
	launchTC := tc
	launchTC.Files.GrantedWriteRoots = append(slices.Clone(tc.Files.GrantedWriteRoots), written...)
	plan, release, err := p.bindLaunch(ctx, launchTC, nil)
	if err != nil {
		return ctx, nil, err
	}
	return gitexec.WithAgentLaunch(ctx, gitexec.AgentLaunch{Plan: plan, Workspace: tc.Host.ActionWorkspace}), func(failed bool) {
		release(context.WithoutCancel(ctx), tools.AgentLaunchOutcome{Failed: failed})
	}, nil
}

// writeRoot is the directory a launch must write to create or replace path:
// path itself once it exists, otherwise the directory that will hold it.
func writeRoot(path string) string {
	if _, err := os.Lstat(path); err == nil {
		return path
	}
	return filepath.Dir(path)
}

// AgentLaunch admits one agent Git command's confined launch; release closes
// its action lease.
type AgentLaunch func(ctx context.Context, tc tools.ToolContext, subject, commandLine string, services []confine.HostService) (plan exec.LaunchPlan, release func(context.Context, tools.AgentLaunchOutcome), err error)

func (p Prepared) commandLine() string {
	return strings.Join(append([]string{"git"}, p.command.args...), " ")
}

func (p Prepared) activityID(tc tools.ToolContext) string {
	if id := strings.TrimSpace(p.execution); id != "" {
		return id
	}
	return strings.TrimSpace(tc.Identity.ToolCallID)
}

// grantedSSHAgent is this call's socket capability for the user's SSH agent,
// which the call requests like any socket; its launch already carries it.
func grantedSSHAgent(ctx context.Context, tc tools.ToolContext) (confine.SocketGrant, bool) {
	agent := gitexec.HostSSHAgentSocket(ctx)
	if agent == "" {
		return confine.SocketGrant{}, false
	}
	resolved := fspath.CanonicalPath(agent)
	for _, grant := range tc.Socket.SocketGrants {
		if grant.ResolvedPath == resolved {
			return grant, true
		}
	}
	return confine.SocketGrant{}, false
}

// NewOwners binds the frozen catalog's Git command specifications. A command
// whose structured tool row exists keeps that operation identity; the rest
// have none and run as catalog-attributed host commands.
func NewOwners(backend Backend) (*Owners, error) {
	if backend == nil {
		return nil, errors.New("git command owners require the Git backend")
	}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	o := &Owners{
		Git:     backend,
		catalog: catalog,
		specs:   map[string]toolcontract.CommandSpecification{},
		ops:     map[string]string{},
		staged:  map[string]map[string]bool{},
	}
	for _, command := range catalog.Commands {
		if _, ok := readForms[command.Name]; ok {
			o.specs[command.Name] = command
		}
		if _, ok := mutateForms[command.Name]; ok {
			o.specs[command.Name] = command
		}
	}
	for name := range readForms {
		if _, ok := o.specs[name]; !ok {
			return nil, fmt.Errorf("git read command %s has no catalog specification", name)
		}
	}
	for name, spec := range o.specs {
		if spec.ReadsWorktree == nil {
			return nil, fmt.Errorf("git command %s does not declare whether it reads the worktree", name)
		}
	}
	for name := range mutateForms {
		if _, ok := o.specs[name]; !ok {
			return nil, fmt.Errorf("git mutation command %s has no catalog specification", name)
		}
	}
	for _, disposition := range catalog.Tools {
		for _, form := range disposition.CommandForms {
			if _, ok := o.specs[form]; ok {
				o.ops[form] = disposition.Tool
			}
		}
	}
	return o, nil
}

// Commands lists the served commands in catalog order.
func (o *Owners) Commands() []string {
	var out []string
	for _, command := range o.catalog.Commands {
		if _, ok := o.specs[command.Name]; ok {
			out = append(out, command.Name)
		}
	}
	return out
}

// Operation returns the structured tool identity a command shares, or "".
func (o *Owners) Operation(command string) string { return o.ops[command] }

func (o *Owners) limit(id string) int64 {
	if n, ok := o.limitOverride[id]; ok {
		return n
	}
	for _, limit := range o.catalog.Language.Limits {
		if limit.ID == id {
			return limit.Maximum
		}
	}
	return 0
}

// Prepared is one bound Git command, ready for admission.
type Prepared struct {
	// Command is the catalog command the argv bound to.
	Command   string
	Operation string
	// Mode is the catalog effect mode; operationMode is the declared finer
	// selection path review and worktree capture read.
	Mode          string
	operationMode toolcontract.OperationMode
	Argv          commandprogram.BoundArgv
	Review        commandprogram.ArgvReview
	command       *command
	owners        *Owners
	paths         *projectpaths.ProgramPaths
	// filesystem supplies the program's shared file effects and pinned inputs.
	filesystem *mutation.Owners
	// execution records the pinned file inputs.
	execution          string
	saveWorktreeDrafts func(context.Context) error
	// request and nested let git bisect run dispatch its check as a child.
	request commandprogram.OperationRequest
	nested  commandprogram.NestedCommand
}

// Prepare binds a reached Git command through the catalog grammar and its
// operand rule. It reads and runs nothing.
func (o *Owners) Prepare(paths *projectpaths.ProgramPaths, filesystem *mutation.Owners, request commandprogram.OperationRequest) (Prepared, error) {
	if err := request.Validate(); err != nil {
		return Prepared{}, err
	}
	spec, ok := o.specs[request.OperationID]
	if !ok || paths == nil {
		return Prepared{}, fmt.Errorf("%s is not a Git command", request.OperationID)
	}
	if err := validateGitEnvironment(spec, request.Environment); err != nil {
		return Prepared{}, err
	}
	bound, err := commandprogram.CatalogBinder{}.Bind(spec, request.Argv)
	if err != nil {
		return Prepared{}, argvRejection(err, spec)
	}
	parsed, err := parseCommand(spec, request.Argv, bound)
	if err != nil {
		return Prepared{}, err
	}
	reviewID := o.ops[spec.Name]
	if reviewID == "" {
		reviewID = spec.Name
	}
	mode, operation, err := selectModes(spec, parsed, bound)
	if err != nil {
		return Prepared{}, err
	}
	review := bound.Review(reviewID)
	review.PathTargets = gitPathTargets(bound, parsed, operation, paths.Cwd().Abs)
	return Prepared{
		Command:       spec.Name,
		Operation:     o.ops[spec.Name],
		Mode:          mode,
		operationMode: operation,
		Argv:          bound,
		Review:        review,
		command:       parsed,
		owners:        o,
		paths:         paths,
		filesystem:    filesystem,
		execution:     request.Invocation.Identity.ExecutionID,
		request:       request,
	}, nil
}

// InvokeOwner runs the bound command once and settles Git's status.
func (p Prepared) InvokeOwner(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (result toolcontract.ProducerResult, err error) {
	if p.command == nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, errors.New("git command is not prepared")
	}
	if streams.Input != nil {
		defer func() { _ = streams.Input.Close() }()
	}
	finish, err := p.enterWorkerView(ctx, tc)
	if err != nil {
		return settle(0, refuseBorrowed(p.command.spec.Name, err), p.command.spec.Name)
	}
	if _, mutates := mutateForms[p.command.spec.Name]; mutates && !p.readsOnly() {
		defer func() {
			if keepErr := finish(); keepErr != nil {
				result, err = p.settleNotKept(result, err, keepErr)
			}
		}()
	}
	if p.owners.Launch == nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, gitexec.ErrLaunchAuthorityRequired
	}
	// Network forms bind their launch once their remotes are admitted, and
	// target forms once the path they create is bound, so the confinement
	// carries exactly those recipients and paths.
	name := p.command.spec.Name
	if _, mutates := mutateForms[name]; mutates && !p.command.spec.ReadsOnly() && !targetForms[name] && (!networkForms[name] || name == "git pull") {
		workspace, err := confine.NewActionWorkspace()
		if err != nil {
			return settle(0, err, p.command.spec.Name)
		}
		defer exec.TrackScratchDir(workspace.Path())()
		tc.Host.ActionWorkspace = workspace
	}
	if !networkForms[p.command.spec.Name] && !targetForms[p.command.spec.Name] {
		plan, release, launchErr := p.bindLaunch(ctx, tc, nil)
		if launchErr != nil {
			return settle(0, launchErr, p.command.spec.Name)
		}
		defer func() {
			release(context.WithoutCancel(ctx), tools.AgentLaunchOutcome{Failed: err != nil || result.Status != 0})
		}()
		ctx = gitexec.WithAgentLaunch(ctx, gitexec.AgentLaunch{Plan: plan, Workspace: tc.Host.ActionWorkspace})
	}
	p.bindWorktreeDrafts(tc)
	ctx = reportRepositoryRead(ctx, p.commandDir())
	if _, ok := mutateForms[p.command.spec.Name]; ok {
		return invokeMutation(ctx, p, tc, streams)
	}
	run := p.run
	if p.command.spec.Name == "git grep" {
		run = p.grep
	}
	status, runErr := run(ctx, tc, streams)
	if runErr == nil {
		runErr = ctx.Err()
	}
	return settle(status, runErr, p.command.spec.Name)
}

// settleNotKept reports that the host could not keep what the command's Git wrote, beside whatever the
// command itself reported.
func (p Prepared) settleNotKept(result toolcontract.ProducerResult, err, keepErr error) (toolcontract.ProducerResult, error) {
	facts := map[string]any{"command": p.command.spec.Name, "git_command_succeeded": err == nil && result.Status == 0}
	maps.Copy(facts, p.keepFacts(keepErr))
	if result.Status == 0 {
		result.Status = 1
	}
	result.PublicationEligible = false
	if result.Terminal == toolcontract.ProducerRefused || result.Terminal == toolcontract.ProducerInterrupted || toolrejection.AsToolReject(err) != nil {
		// The command's own refusal stands first: the next command that writes reports objects that
		// are still not kept.
		return result, errors.Join(err, keepErr)
	}
	// Only a refused result has its message delivered.
	result.Terminal, result.StopCode = toolcontract.ProducerRefused, policycode.GitObjectsNotKept
	return result, errors.Join(err, keepErr, &toolrejection.ToolReject{Code: policycode.GitObjectsNotKept, Data: facts})
}

// keepCauseFacts and tooManyFacts name the fact by which GIT_OBJECTS_NOT_KEPT states each cause.
var (
	keepCauseFacts = map[privategit.KeepCause]string{
		privategit.CauseCheckTimedOut:        "git_check_timed_out",
		privategit.CauseCheckNotConfined:     "git_check_not_confined",
		privategit.CauseCheckFailed:          "git_check_failed",
		privategit.CauseStoreFailed:          "git_store_failed",
		privategit.CauseRepositoryUnreadable: "git_repository_unreadable",
	}
	tooManyFacts = map[privategit.EntryKind]string{
		privategit.EntriesRefs:         "git_too_many_refs",
		privategit.EntriesRefNameParts: "git_too_many_ref_name_parts",
		privategit.EntriesLooseObjects: "git_too_many_loose_objects",
		privategit.EntriesPackFiles:    "git_too_many_pack_files",
	}
)

// refuseBorrowed names the folder a repository borrows objects from, when the project does not hold it.
func refuseBorrowed(command string, err error) error {
	borrowed := (*privategit.BorrowedObjectsError)(nil)
	if !errors.As(err, &borrowed) {
		return err
	}
	return errors.Join(&toolrejection.ToolReject{
		Code: policycode.GitObjectsBorrowed, Data: map[string]any{"command": command, "path": borrowed.Folder}, BeforeEffect: true,
	}, err)
}

// keepFacts says what the host could not keep, of which repository and why.
func (p Prepared) keepFacts(keepErr error) map[string]any {
	facts := map[string]any{}
	kept := (*privategit.KeepError)(nil)
	if !errors.As(keepErr, &kept) {
		return facts
	}
	facts["git_objects_not_copied"] = kept.Objects != nil
	if dir := p.commandDir(); dir != "" {
		if repo, found := gitrepo.Discover(dir); found && !sameFolder(repo.Root, kept.Worktree) {
			facts["git_repository"] = kept.Worktree
		} else {
			facts["git_head"] = kept.Head
		}
	} else {
		facts["git_head"] = kept.Head
	}
	if kept.Objects == nil {
		return facts
	}
	tooMany := (*privategit.TooManyEntriesError)(nil)
	switch {
	case errors.As(kept.Objects, &tooMany):
		facts["limit"] = tooMany.Limit
		switch tooMany.Kind {
		case privategit.EntriesRefs:
			facts["git_too_many_refs"] = true
		case privategit.EntriesRefNameParts:
			facts["git_too_many_ref_name_parts"] = true
		case privategit.EntriesLooseObjects:
			facts["git_too_many_loose_objects"] = true
		case privategit.EntriesPackFiles:
			facts["git_too_many_pack_files"] = true
		default:
			if name := tooManyFacts[tooMany.Kind]; name != "" {
				facts[name] = true
			}
		}
	case kept.Cause != "":
		switch kept.Cause {
		case privategit.CauseCheckTimedOut:
			facts["git_check_timed_out"] = true
		case privategit.CauseCheckNotConfined:
			facts["git_check_not_confined"] = true
		case privategit.CauseCheckFailed:
			facts["git_check_failed"] = true
		case privategit.CauseStoreFailed:
			facts["git_store_failed"] = true
		case privategit.CauseRepositoryUnreadable:
			facts["git_repository_unreadable"] = true
		default:
			if name := keepCauseFacts[kept.Cause]; name != "" {
				facts[name] = true
			}
		}
	}
	return facts
}

func sameFolder(a, b string) bool {
	first, firstErr := os.Stat(a)
	second, secondErr := os.Stat(b)
	return firstErr == nil && secondErr == nil && os.SameFile(first, second)
}

// readsOnly reports whether the command's declaration says that the form called only reads.
func (p Prepared) readsOnly() bool { return p.operationMode.ReadOnly || p.command.spec.ReadsOnly() }

// enterWorkerView prepares a write-leg worker's private view before any form runs, so a read sees the
// view's own repository, initialized on first use. A branch with no managed view has no repository a
// worker may touch, and the form is refused rather than run against whatever Git would discover.
func (p Prepared) enterWorkerView(ctx context.Context, tc tools.ToolContext) (func() error, error) {
	noop := func() error { return nil }
	if tc.Identity.WorkerJobID == "" || strings.TrimSpace(tc.Source.WorkerBranchRoot) == "" {
		return noop, nil
	}
	_, finish, managed, err := privategit.PrepareManagerViewOperation(ctx, p.owners.PrivateGit, tools.HostWriteRoot(tc), tools.WorkerFolderName(tc))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, privategit.ErrNoSourceRepository) {
		// The view's sources hold no repository, which Git itself reports to the form.
		return noop, nil
	}
	if err != nil {
		return noop, err
	}
	if !managed {
		if _, statErr := os.Lstat(filepath.Join(tools.HostWriteRoot(tc), ".git")); errors.Is(statErr, fs.ErrNotExist) {
			// The branch holds no repository; Git reports that to the form itself.
			return noop, nil
		}
		return noop, &toolrejection.ToolReject{Code: policycode.GitOperationPrecondition, Data: map[string]any{"reason": "addressed_session_required", "git_addressed_session_required": true}}
	}
	return finish, nil
}

// settle projects Git's exit onto the producer contract. Read commands have
// no effect; diff --exit-code and merge-base --is-ancestor report status 1
// as an answer, which still publishes.
func settle(status int, err error, name string) (toolcontract.ProducerResult, error) {
	if err != nil {
		result := toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}
		if reject := toolrejection.AsToolReject(err); reject != nil {
			result.Terminal, result.StopCode = toolcontract.ProducerRefused, reject.Code
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			result.Status, result.Terminal, result.StopCode = 130, toolcontract.ProducerInterrupted, policycode.Code{}
		}
		return result, err
	}
	result := toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}
	result.PublicationEligible = status == 0
	if status == 1 && (name == "git diff" || name == "git merge-base") {
		result.PublicationEligible, result.PublicationBasis = true, toolcontract.NativeComparisonPublication
	}
	return result, nil
}

// argvRejection maps a binder error to its catalog rejection.
func argvRejection(err error, spec toolcontract.CommandSpecification) error {
	var argvErr *commandprogram.ArgvError
	if !errors.As(err, &argvErr) {
		return err
	}
	return errors.Join(err, &toolrejection.ToolReject{Code: argvErr.Code, Data: map[string]any{
		"command": spec.Name, "word": argvErr.Word, "expected": argvErr.Expected, "expected_form": spec.Argv,
		"source_start_byte": argvErr.Span.StartByte, "source_end_byte": argvErr.Span.EndByte, "source_line": argvErr.Span.Line, "source_column": argvErr.Span.Column,
	}})
}

var blockedGitEnvKeys = map[string]bool{
	"SSH_AUTH_SOCK":       true,
	"SSH_ASKPASS":         true,
	"SSH_ASKPASS_REQUIRE": true,
}

func validateGitEnvironment(spec toolcontract.CommandSpecification, entries []string) error {
	for _, entry := range entries {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(name)
		if blockedGitEnvKeys[strings.ToUpper(trimmed)] {
			return operandInvalid(spec, entry, "an environment without SSH transport override variables")
		}
		if _, err := exec.AgentLaunchOptions(exec.LaunchPlan{}, "", []string{entry}, nil); err != nil {
			return operandInvalid(spec, entry, "an environment without host-reserved variables")
		}
	}
	return nil
}
