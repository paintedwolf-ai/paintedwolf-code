package gitcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sshproxy"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func runNetwork(ctx context.Context, p Prepared, tc tools.ToolContext, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer, certainty toolcontract.EffectCertainty) (toolcontract.ProducerResult, error) {
	ctx, forget := attributeRemotes(ctx, p, tc, repo.Root)
	defer forget()
	admitted, err := authorizeRepoNetwork(ctx, p, tc, repo.Root, stderr)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	ctx, launch, err := bindNetworkLaunch(ctx, p, tc, admitted)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	failed, exitCode := true, 128
	var diagnostics []byte
	defer func() { launch.done(exitCode, failed, out.written > 0) }()
	if launch.setupErr != nil {
		writeLine(stderr, fmt.Sprintf("fatal: %s: managed SSH transport setup failed", p.command.spec.Name))
		return toolcontract.ProducerResult{Status: 128, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
	}
	var code int
	diagnostics, code, err = p.owners.Git.NetworkCommand(ctx, repo.Root, p.command.args, out)
	if err == nil {
		exitCode = code
	}
	failed = err != nil || code != 0 || out.err != nil
	read := networkRead{wroteStdout: out.written > 0, wroteStderr: len(diagnostics) > 0}
	if p.command.spec.Name == "git fetch" {
		// Fetched objects arrive in the object store, which later reads open.
		read.trees = []string{repo.CommonDir}
	}
	reportNetworkRead(ctx, admitted, read)
	if out.err != nil {
		return settleMutationError(out.err, certainty)
	}
	if len(diagnostics) > 0 {
		_, _ = stderr.Write(diagnostics)
	}
	// A failed fetch or push may already have updated some refs here or on
	// the remote; only a read-only command fails without effect.
	effect := toolcontract.EffectUnknown
	if certainty == toolcontract.EffectNone {
		effect = toolcontract.EffectNone
	}
	if err != nil {
		return settleGitError(err, stderr, effect)
	}
	if code != 0 {
		if refusal := launch.refusal(p.command.spec.Name); refusal != nil {
			return settleMutationError(refusal, effect)
		}
		return toolcontract.ProducerResult{Status: code, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: effect}, nil
	}
	return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: certainty}, nil
}

func runPull(ctx context.Context, p Prepared, tc tools.ToolContext, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	ctx, forget := attributeRemotes(ctx, p, tc, repo.Root)
	defer forget()
	admitted, err := authorizeRepoNetwork(ctx, p, tc, repo.Root, stderr)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	ctx, launch, err := bindNetworkLaunch(ctx, p, tc, admitted)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	failed, exitCode := true, 128
	var diagnostics []byte
	defer func() { launch.done(exitCode, failed, out.written > 0) }()
	if launch.setupErr != nil {
		writeLine(stderr, fmt.Sprintf("fatal: %s: managed SSH transport setup failed", p.command.spec.Name))
		return toolcontract.ProducerResult{Status: 128, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
	}
	fetchArgs := []string{"fetch"}
	if has(p.Argv, "-q") {
		fetchArgs = append(fetchArgs, "-q")
	}
	fetchArgs = append(fetchArgs, p.Argv.Operands().Values()...)
	var code int
	diagnostics, code, err = p.owners.Git.NetworkCommand(ctx, repo.Root, fetchArgs, out)
	if err == nil {
		exitCode = code
	}
	failed = err != nil || code != 0 || out.err != nil
	reportNetworkRead(ctx, admitted, networkRead{wroteStdout: out.written > 0, wroteStderr: len(diagnostics) > 0, trees: []string{repo.CommonDir}})
	if out.err != nil {
		return settleMutationError(out.err, toolcontract.EffectUnknown)
	}
	if len(diagnostics) > 0 {
		_, _ = stderr.Write(diagnostics)
	}
	// The fetch may have updated remote-tracking refs before it failed.
	if err != nil {
		return settleGitError(err, stderr, toolcontract.EffectUnknown)
	}
	if code != 0 {
		if refusal := launch.refusal(p.command.spec.Name); refusal != nil {
			return settleMutationError(refusal, toolcontract.EffectUnknown)
		}
		return toolcontract.ProducerResult{Status: code, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectUnknown}, nil
	}
	if len(admitted.urls) == 0 {
		failed = true
		return settleMutationError(&toolrejection.ToolReject{
			Code: policycode.GitOperationPrecondition,
			Data: map[string]any{"reason": "fetch_head_missing", "tool": "git_pull"},
		}, toolcontract.EffectUnknown)
	}
	req := git.OperationRequest{Kind: "merge", Mode: "ff", Ref: "FETCH_HEAD"}
	if has(p.Argv, "--rebase") {
		req = git.OperationRequest{Kind: "rebase", Ref: "FETCH_HEAD"}
	} else if has(p.Argv, "--ff-only") {
		req.Mode = "ff_only"
	}
	mut := p.mutations()
	res, opErr := mut.Operate(ctx, tc, req)
	result, err := settleOperate(ctx, p, res, out, stderr, has(p.Argv, "-q"), opErr)
	exitCode = result.Status
	failed = err != nil || result.Status != 0
	// The merge or rebase places fetched content in the files it changed, and
	// its summary names them.
	var files []string
	for _, file := range res.Changed {
		path := filepath.Join(repo.Root, filepath.FromSlash(file.Path))
		if _, err := os.Lstat(path); err == nil {
			files = append(files, path)
		}
	}
	reportNetworkRead(ctx, admitted, networkRead{wroteStdout: out.written > 0, files: files})
	return result, err
}

func runClone(ctx context.Context, p Prepared, tc tools.ToolContext, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	dir, status, err := resolveCommandDir(ctx, p, stderr, true)
	if err != nil || status != 0 {
		return settle(status, err, p.command.spec.Name)
	}
	ops := p.Argv.Operands().Values()
	rawURL := ops[0]
	ctx, forget := attributeRemotes(ctx, p, tc, dir)
	defer forget()
	admitted := admittedRemotes{urls: []string{rawURL}}
	if err := authorizeRemote(ctx, p, dir, rawURL, false, &admitted, stderr); err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	var destTarget string
	if len(ops) == 2 {
		destTarget = ops[1]
	} else {
		destTarget = defaultCloneDirName(rawURL)
		if destTarget == "" {
			return settleMutationError(operandInvalid(p.command.spec, rawURL, "a repository URL with a directory name or explicit DIR"), toolcontract.EffectNone)
		}
	}
	if !filepath.IsAbs(destTarget) {
		destTarget = filepath.Join(dir, destTarget)
	}
	boundDest, err := p.paths.Bind(ctx, destTarget, true)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	admitted.writes = append(admitted.writes, filepath.Dir(boundDest.Resolved.Abs))
	ctx, launch, err := bindNetworkLaunch(ctx, p, tc, admitted)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	failed, exitCode := true, 128
	var diagnostics []byte
	defer func() { launch.done(exitCode, failed, out.written > 0) }()
	if launch.setupErr != nil {
		writeLine(stderr, fmt.Sprintf("fatal: %s: managed SSH transport setup failed", p.command.spec.Name))
		return toolcontract.ProducerResult{Status: 128, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
	}
	var flags []string
	if has(p.Argv, "-q") {
		flags = append(flags, "-q")
	}
	if branch, ok := optionValue(p.Argv, "-b"); ok {
		if err := gitargv.ValidateRefArg(branch); err != nil {
			return settleMutationError(operandInvalid(p.command.spec, branch, "a valid branch name"), toolcontract.EffectNone)
		}
		flags = append(flags, "-b", branch)
	}
	if depth, ok := optionValue(p.Argv, "--depth"); ok {
		flags = append(flags, "--depth", depth)
	}
	if has(p.Argv, "--single-branch") {
		flags = append(flags, "--single-branch")
	}
	resolvedURL := resolveLocalCloneSource(dir, rawURL)
	var code int
	diagnostics, code, err = git.CloneCommand(ctx, resolvedURL, boundDest.Resolved.Abs, flags, out)
	if err == nil {
		exitCode = code
	}
	failed = err != nil || code != 0 || out.err != nil
	read := networkRead{wroteStdout: out.written > 0, wroteStderr: len(diagnostics) > 0}
	if !errors.Is(err, git.ErrCloneDestinationExists) {
		read.trees = []string{boundDest.Resolved.Abs}
	}
	reportNetworkRead(ctx, admitted, read)
	if out.err != nil {
		return settleMutationError(out.err, toolcontract.EffectUnknown)
	}
	if len(diagnostics) > 0 {
		_, _ = stderr.Write(diagnostics)
	}
	if err != nil {
		if errors.Is(err, git.ErrCloneDestinationExists) {
			_, _ = fmt.Fprintf(stderr, "fatal: destination path '%s' already exists and is not an empty directory.\n", filepath.Base(boundDest.Resolved.Abs))
			return toolcontract.ProducerResult{Status: 128, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
		}
		return settleGitError(err, stderr, toolcontract.EffectNone)
	}
	if code != 0 {
		if refusal := launch.refusal(p.command.spec.Name); refusal != nil {
			return settleMutationError(refusal, toolcontract.EffectNone)
		}
		return toolcontract.ProducerResult{Status: code, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
	}
	return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
}

// admittedRemotes is what a network command was authorized to reach: its
// remote URLs, and the local repositories among them it may read or write.
type admittedRemotes struct {
	urls          []string
	reads, writes []string
	// stores are the object stores of local repositories the command reads, and
	// recordOrigins records what it fills from them.
	stores        []string
	recordOrigins func(...evidence.FileChange)
}

// authorizeRepoNetwork admits every URL the command will contact, as Git
// itself resolves them, then confirms the resolution still holds once any
// approval wait ends.
func authorizeRepoNetwork(ctx context.Context, p Prepared, tc tools.ToolContext, repoRoot string, stderr io.Writer) (admittedRemotes, error) {
	intent := gitexec.RemoteIntent{Push: p.command.spec.Name == "git push"}
	if p.command.spec.Name == "git fetch" && has(p.Argv, "--all") {
		intent.All = true
	} else if ops := p.Argv.Operands().Values(); len(ops) > 0 {
		intent.Remote = ops[0]
	}
	urls, err := gitexec.ResolveRemoteURLs(ctx, repoRoot, intent)
	if err != nil {
		writeLine(stderr, fmt.Sprintf("fatal: %s: '%s' does not appear to be a git repository [COMMAND_OPERAND_INVALID]", p.command.spec.Name, intent.Remote))
		return admittedRemotes{}, &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid, Data: map[string]any{"command": p.command.spec.Name, "word": intent.Remote, "expected": "a configured remote or a repository URL", "reason": "Git cannot resolve the remote to a URL."}}
	}
	admitted := admittedRemotes{urls: urls}
	for _, rawURL := range urls {
		if err := authorizeRemote(ctx, p, repoRoot, rawURL, intent.Push, &admitted, stderr); err != nil {
			return admittedRemotes{}, err
		}
	}
	if current, err := gitexec.ResolveRemoteURLs(ctx, repoRoot, intent); err != nil || !slices.Equal(current, urls) {
		writeLine(stderr, fmt.Sprintf("fatal: %s: the remote configuration changed while it was being authorized [GIT_REMOTE_CHANGED]", p.command.spec.Name))
		return admittedRemotes{}, &toolrejection.ToolReject{Code: policycode.GitRemoteChanged, Retryable: true, Data: map[string]any{"command": p.command.spec.Name}}
	}
	return admitted, nil
}

// networkLaunch is one network command's bound launch: done settles it with
// Git's exit status and whether the command failed.
type networkLaunch struct {
	done        func(exitCode int, failed, wroteStdout bool)
	setupErr    error
	credentials *gitexec.AgentCredentials
	ssh         *gitexec.AgentSSH
}

// refusal is the typed refusal a failed command settles with when Git asked
// for a saved credential the person kept from its recipient.
func (l networkLaunch) refusal(form string) error {
	if reject := credentialDenied(form, l.credentials.Declined()); reject != nil {
		return reject
	}
	return nil
}

// bindNetworkLaunch binds the command's confined launch for what was
// admitted: a credential service scoped to its HTTP recipients, which hands
// Git a saved credential only once its release to that recipient is
// reviewed, the local repositories it may read or write, and the user's SSH
// agent when the call holds that socket capability.
func bindNetworkLaunch(ctx context.Context, p Prepared, tc tools.ToolContext, admitted admittedRemotes) (context.Context, networkLaunch, error) {
	// The review card belongs to this command's call.
	reviewCtx := secretmatch.WithAskAttribution(ctx, secretmatch.AskAttribution{
		SessionID: tc.Identity.SessionID, RootSessionID: tc.ChatSessionID(), ProjectID: tc.Identity.ProjectID,
		ProjectDir: tc.ActiveRootPath(), ToolCallID: tc.Identity.ToolCallID,
	})
	credentials, err := gitexec.StartAgentCredentials(ctx, func(r gitexec.Recipient, c gitexec.Credential) bool {
		return p.owners.releaseCredential(reviewCtx, r, c)
	})
	if err != nil {
		return ctx, networkLaunch{}, err
	}
	service, releaseService, err := confine.ServeHostSocket(credentials.Socket())
	if err != nil {
		_ = credentials.Close()
		return ctx, networkLaunch{}, err
	}
	services := []confine.HostService{service}
	hasSSHRemote := slices.ContainsFunc(admitted.urls, isSSHRemote)
	primaryDest, primaryHost, primaryPort := primarySSHDestination(admitted.urls)
	agent, hasAgent := grantedSSHAgent(ctx, tc)
	hostAgent := gitexec.HostSSHAgentSocket(ctx)
	var sshService *gitexec.AgentSSH
	var withheld *sshproxy.WithheldAgent
	var sshSetupErr error
	if hasSSHRemote {
		startSSH := p.owners.StartSSH
		if startSSH == nil {
			startSSH = gitexec.StartAgentSSH
		}
		sshService, sshSetupErr = startSSH(ctx, nil)
		if sshSetupErr == nil && sshService != nil {
			services = append(services, sshService.HostService())
			if !hasAgent && hostAgent != "" {
				withheld, _ = gitexec.StartWithheldAgent(ctx)
				if withheld != nil {
					services = append(services, withheld.HostService())
				}
			}
		}
	}
	launchTC := tc
	launchTC.Files.SessionReadPaths = append(slices.Clone(tc.Files.SessionReadPaths), admitted.reads...)
	launchTC.Files.GrantedWriteRoots = append(slices.Clone(tc.Files.GrantedWriteRoots), admitted.writes...)
	plan, release, err := p.bindLaunch(ctx, launchTC, services)
	if err != nil {
		if sshService != nil {
			_ = sshService.Close()
		}
		if withheld != nil {
			withheld.Close()
		}
		releaseService()
		_ = credentials.Close()
		return ctx, networkLaunch{}, err
	}
	mediatedSSH := plan.Confinement != nil && plan.Confinement.Network == confine.NetworkProxyOnly && plan.ActionLease != nil
	if !mediatedSSH {
		sshSetupErr = nil
		if withheld != nil {
			withheld.Close()
			withheld = nil
		}
	}
	if sshService != nil {
		if mediatedSSH {
			sshService.BindExecution(p.execution, plan.ActionLease)
		} else {
			_ = sshService.Close()
			sshService = nil
		}
	}
	if hasAgent {
		// The launch dials the capability's endpoint, which differs from the
		// agent's own path where confinement relays sockets.
		reference, _ := confine.SocketEndpointReferences(agent.ApprovedPath)
		plan = plan.WithExtraEnv("SSH_AUTH_SOCK=" + reference)
	} else if withheld != nil {
		plan = plan.WithExtraEnv("SSH_AUTH_SOCK=" + withheld.Socket())
	}
	credentials.Admit(admitted.urls...)
	done := func(exitCode int, failed, wroteStdout bool) {
		if sshService != nil {
			_ = sshService.Close()
		}
		requestedAgent := ""
		if withheld != nil {
			withheld.Close()
			if withheld.IdentitiesRequested() {
				requestedAgent = hostAgent
			}
		}
		outcome := tools.AgentLaunchOutcome{Failed: failed}
		var transportObs confine.GitTransportObservation
		if hasSSHRemote && mediatedSSH {
			if sshSetupErr != nil {
				transportObs = confine.SummarizeGitTransport(
					p.execution, p.commandLine(), exitCode, failed,
					"host_setup", "service_start_failed", primaryDest, primaryHost, primaryPort, nil,
				)
			} else if sshService != nil {
				transportObs = sshService.Observation(p.execution, p.commandLine(), exitCode, failed, primaryDest, primaryHost, primaryPort)
			}
			if transportObs.Cause != "" {
				outcome.GitTransport = &transportObs
			}
		}
		if failed && hasSSHRemote {
			settleCtx := context.WithoutCancel(ctx)
			sshObs, refusals, suppress := evaluateGitSSHRecovery(settleCtx, gitSSHLaunchInput{
				commandLine:    p.commandLine(),
				dest:           primaryDest,
				mediated:       mediatedSSH,
				confinement:    plan.Confinement,
				lease:          plan.ActionLease,
				hasAgent:       hasAgent,
				requestedAgent: requestedAgent,
				exitCode:       exitCode,
				failed:         failed,
				wroteStdout:    wroteStdout,
				transport:      transportObs,
			})
			outcome.SSHRecovery = sshObs
			outcome.Refusals = refusals
			outcome.SuppressSSHSpeculation = suppress
		}
		release(context.WithoutCancel(ctx), outcome)
		releaseService()
		_ = credentials.Close()
	}
	return gitexec.WithAgentLaunch(ctx, gitexec.AgentLaunch{
		Plan: plan, Workspace: tc.Host.ActionWorkspace, Credentials: credentials, SSH: sshService, WithheldAgent: withheld,
	}), networkLaunch{done: done, setupErr: sshSetupErr, credentials: credentials, ssh: sshService}, nil
}

func primarySSHDestination(urls []string) (dest, host string, port uint16) {
	for _, raw := range urls {
		if !isSSHRemote(raw) {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(remoteNetworkHost(raw)))
		if h == "" {
			continue
		}
		p := uint16(22)
		if strings.Contains(raw, "://") {
			if parsed, err := url.Parse(raw); err == nil && parsed.Port() != "" {
				if parsedPort, err := strconv.ParseUint(parsed.Port(), 10, 16); err == nil && parsedPort > 0 {
					p = uint16(parsedPort)
				}
			}
		}
		if ep, err := egressproxy.ParseTCPEndpoint(h, p); err == nil {
			return ep.DialAddr(), ep.Host, ep.Port
		}
		return net.JoinHostPort(h, strconv.Itoa(int(p))), h, p
	}
	return "", "", 0
}

func isSSHRemote(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "ssh://") ||
		strings.HasPrefix(lower, "git+ssh://") ||
		strings.HasPrefix(lower, "ssh+git://") ||
		!strings.Contains(lower, "://") && remoteNetworkHost(raw) != ""
}

// remoteHelperURL is Git's <transport>::<address> form, which runs the
// git-remote-<transport> program.
var remoteHelperURL = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*::`)

// admitLocalRepository binds a local remote through filesystem authority:
// the path the remote names and every directory Git opens through it, its
// git directory, common directory and object store, write for push, and the
// alternate object stores it only reads.
func admitLocalRepository(ctx context.Context, p Prepared, local string, push bool, admitted *admittedRemotes) error {
	bound, err := p.paths.Bind(ctx, local, push)
	if err != nil {
		return err
	}
	admit := func(path string, write bool) {
		if write {
			admitted.writes = append(admitted.writes, path)
		} else {
			admitted.reads = append(admitted.reads, path)
		}
	}
	admit(bound.Resolved.Abs, push)
	own, shared, ok := gitrepo.RepositoryDirs(bound.Resolved.Abs)
	if !ok {
		return nil
	}
	if !push {
		if admitted.recordOrigins, err = evidence.BeginFileChanges(ctx); err != nil {
			return err
		}
		admitted.stores = append(admitted.stores, slices.Concat(own, shared)...)
	}
	for _, group := range []struct {
		dirs  []string
		write bool
	}{{own, push}, {shared, false}} {
		for _, path := range group.dirs {
			if within(bound.Resolved.Abs, path) {
				continue
			}
			reached, err := p.paths.Bind(ctx, path, group.write)
			if err != nil {
				return err
			}
			admit(reached.Resolved.Abs, group.write)
		}
	}
	return nil
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// authorizeRemote admits one remote: network hosts through the egress gate,
// local repositories through filesystem authority, write for push.
func authorizeRemote(ctx context.Context, p Prepared, dir, rawURL string, push bool, admitted *admittedRemotes, stderr io.Writer) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	if err := gitargv.ValidateCloneURL(rawURL); err != nil {
		writeLine(stderr, fmt.Sprintf("fatal: %s: invalid remote '%s' [COMMAND_OPERAND_INVALID]", p.command.spec.Name, rawURL))
		return &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid, Data: map[string]any{"command": p.command.spec.Name, "word": rawURL, "expected": "a safe remote URL", "reason": "The remote is not a URL or path Git can fetch from safely."}}

	}
	if remoteHelperURL.MatchString(rawURL) {
		writeLine(stderr, fmt.Sprintf("fatal: %s: remote helper '%s' is not available [COMMAND_OPERAND_INVALID]", p.command.spec.Name, rawURL))
		return &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid, Data: map[string]any{"command": p.command.spec.Name, "word": rawURL, "expected": "a remote over https, http, ssh or git, or a local repository", "reason": "A remote helper runs a local program the URL names."}}
	}
	host := remoteNetworkHost(rawURL)
	if host == "" {
		local, ok := gitargv.LocalCloneSourcePath(rawURL)
		if !ok {
			writeLine(stderr, fmt.Sprintf("fatal: %s: invalid remote '%s' [COMMAND_OPERAND_INVALID]", p.command.spec.Name, rawURL))
			return &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid, Data: map[string]any{"command": p.command.spec.Name, "word": rawURL, "expected": "a local repository path or file:// URL", "reason": "Git cannot name a local repository from the remote."}}
		}
		if !filepath.IsAbs(local) {
			local = filepath.Join(dir, local)
		}
		return admitLocalRepository(ctx, p, local, push, admitted)
	}
	if err := egressgate.AwaitTransport(ctx, remoteTransport(rawURL, host)); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		writeLine(stderr, fmt.Sprintf("fatal: %s: remote host '%s' denied [GIT_REMOTE_HOST_DENIED]", p.command.spec.Name, host))
		return &toolrejection.ToolReject{Code: policycode.GitRemoteHostDenied, Data: map[string]any{"command": p.command.spec.Name, "host": host}}
	}
	return nil
}

// attributeRemotes attributes the command's remote admission to its action
// and keeps the decisions until Git has finished with them.
func attributeRemotes(ctx context.Context, p Prepared, tc tools.ToolContext, dir string) (context.Context, func()) {
	if egressgate.From(ctx) != nil {
		return ctx, func() {}
	}
	sessionID := tc.Identity.SessionID
	if sessionID == "" {
		sessionID = "gitcmd"
	}
	actionID := tc.EffectActionID()
	ctx = egressgate.WithAttribution(ctx, confine.EgressCommand{
		SessionID:     sessionID,
		RootSessionID: tc.ChatSessionID(),
		ProjectID:     tc.Identity.ProjectID,
		ProjectDir:    dir,
		ToolCallID:    tc.Identity.ToolCallID,
		// The same identity the confined launch's own dials carry, so its card
		// names the command and offers its network for the chat.
		Image:       "git",
		ToolName:    "git",
		CommandLine: p.commandLine(),
		ActionID:    actionID,
	})
	return ctx, func() { confine.ForgetEgressAction(sessionID, actionID) }
}

// remoteTransport is the mediated connection Git opens for a network remote:
// a CONNECT tunnel for HTTPS, a proxied request for HTTP, and a SOCKS stream
// for SSH and the Git protocol.
func remoteTransport(rawURL, host string) egressproxy.Endpoint {
	transport, port := egressproxy.TransportSocksTCP, "22"
	if strings.Contains(rawURL, "://") {
		u, err := url.Parse(rawURL)
		if err == nil {
			switch strings.ToLower(u.Scheme) {
			case "https":
				transport, port = egressproxy.TransportHTTPConnect, "443"
			case "http":
				transport, port = egressproxy.TransportHTTPRequest, "80"
			case "git":
				port = "9418"
			}
			if u.Port() != "" {
				port = u.Port()
			}
		}
	}
	ep, err := egressproxy.ParseHTTPEndpoint(net.JoinHostPort(host, port), transport)
	if err != nil {
		return egressproxy.Endpoint{Transport: transport, Host: host}
	}
	return ep
}

func remoteNetworkHost(rawURL string) string {
	lower := strings.ToLower(rawURL)
	if strings.HasPrefix(lower, "file://") {
		return ""
	}
	if strings.Contains(lower, "://") {
		u, err := url.Parse(rawURL)
		if err != nil {
			return rawURL
		}
		return strings.TrimSpace(u.Hostname())
	}
	hostPart := rawURL
	if at := strings.IndexByte(hostPart, '@'); at >= 0 && (strings.IndexByte(hostPart, '/') < 0 || at < strings.IndexByte(hostPart, '/')) {
		hostPart = hostPart[at+1:]
	}
	if strings.HasPrefix(hostPart, "[") {
		if closeIdx := strings.Index(hostPart, "]:"); closeIdx > 1 {
			return strings.TrimSpace(hostPart[1:closeIdx])
		}
	}
	if colon := strings.IndexByte(rawURL, ':'); colon > 0 && !strings.Contains(rawURL[:colon], "/") && !strings.Contains(rawURL[:colon], `\`) {
		host := rawURL[:colon]
		if at := strings.LastIndexByte(host, '@'); at >= 0 {
			host = host[at+1:]
		}
		return strings.TrimSpace(host)
	}
	return ""
}

func resolveLocalCloneSource(dir, rawURL string) string {
	if strings.Contains(rawURL, "://") || remoteNetworkHost(rawURL) != "" || filepath.IsAbs(rawURL) {
		return rawURL
	}
	candidate := filepath.Join(dir, rawURL)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return rawURL
}

func defaultCloneDirName(rawURL string) string {
	trimmed := strings.TrimRight(rawURL, "/")
	if strings.Contains(trimmed, "://") {
		if u, err := url.Parse(trimmed); err == nil && u.Path != "" {
			trimmed = strings.TrimRight(u.Path, "/")
		}
	} else if colon := strings.LastIndexByte(trimmed, ':'); colon >= 0 {
		trimmed = trimmed[colon+1:]
	}
	base := filepath.Base(trimmed)
	base = strings.TrimSuffix(base, ".git")
	if base == "" || base == "." || base == "/" {
		return ""
	}
	return base
}
