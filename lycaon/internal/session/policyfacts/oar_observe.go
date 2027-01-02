package policyfacts

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rowsecrets"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"

	"github.com/lycaon/lycaon/pkg/api"
)

// ObserveConfine publishes post-invoke boundary facts.
func ObserveConfine(gc *oar.GuardContext, obs confine.Observation) {
	if gc == nil {
		return
	}
	observeSettled(gc, obs.Settled)
	if obs.OutputLeftOpen {
		gc.Execution.OutputLeftOpen = true
		gc.PutRejectData(policycode.CommandOutputLeftOpen.String(), map[string]any{"tool": gc.Invocation.Tool})
	}
	if !obs.Applied {
		return
	}
	gc.Execution.ConfineApplied = true
	gc.Execution.NetworkMode = obs.Network
	gc.Execution.DenialSubject = obs.DenialSubject
	gc.Execution.ConfineSignals = append([]string(nil), obs.Signals...)
	if !obs.Running {
		gc.Execution.FailedStages = append([]string(nil), obs.FailedStages...)
	}
	gc.Execution.CompletedStages = append([]string(nil), obs.SucceededStages...)
	gc.Execution.ProcessRunning = obs.Running
	observeRefusedPrograms(gc, obs)
	gc.Execution.GHCredentialStoreRefused = obs.RefusedFailed.RefusedRecovery("gh", confine.RecoverCredentialStore)
	data := map[string]any{"tool": gc.Invocation.Tool}
	if obs.Running && obs.RunningHandle != "" {
		data["live_command_handles"] = []string{obs.RunningHandle}
	}
	if dest := obs.Destination; dest != "" {
		data["destination"] = dest
	}
	if obs.Port > 0 {
		data["port"] = strconv.Itoa(obs.Port)
	}
	if len(obs.SucceededStages) > 0 {
		data["completed_stages"] = append([]string(nil), obs.SucceededStages...)
	}
	if gc.Execution.GHCredentialStoreRefused {
		data["gh_credential_store_refused"] = true
	}
	if obs.Settled.Count > 0 {
		data["settled_processes"] = int64(obs.Settled.Count)
	}
	observeGitTransport(gc, obs.GitTransports, data)
	observeSSHRecovery(gc, obs.SSHRecoveries, data)
	for _, code := range hintregistry.CodesIn(hintregistry.FamilySandboxPostInvoke) {
		gc.PutRejectData(code, data)
	}
}

// observeRefusedPrograms publishes what the sandbox refused, and the programs
// that did not succeed after it. A capability can be advised once the command has
// ended and such a program had failed; then only what those were refused counts.
func observeRefusedPrograms(gc *oar.GuardContext, obs confine.Observation) {
	execution := &gc.Execution
	execution.RefusedFailedCommands, execution.RefusedFailedOperations = obs.RefusedFailed.Commands(), refusedOperations(obs.RefusedFailed)
	execution.RefusedStoppedCommands, execution.RefusedStoppedOperations = obs.RefusedStopped.Commands(), refusedOperations(obs.RefusedStopped)
	refusals := obs.Refusals
	if execution.SandboxAdviceApplies() {
		refusals = obs.RefusedFailed.Refusals()
	}
	observeSandboxRefusals(gc, obs.Unanswered(refusals))
}

func refusedOperations(programs confine.RefusedPrograms) []string {
	var out []string
	for _, refusal := range programs.Refusals().Refusals {
		out = appendUnique(out, refusal.Display())
	}
	return out
}

// observeSettled publishes what the host ended, with or without a sandbox.
func observeSettled(gc *oar.GuardContext, settled confine.Settled) {
	if settled.Count <= 0 {
		return
	}
	execution := &gc.Execution
	execution.SettledProcesses, execution.SettledPrograms = int64(settled.Count), slices.Clone(settled.Names)
	execution.SettledSandboxed, execution.SettledUnsandboxed = settled.Sandboxed, settled.Unsandboxed
	execution.SettledAtEnd, execution.SettledAtStop, execution.SettledAtTimeLimit = settled.AtEnd, settled.AtStop, settled.AtTimeLimit
	gc.PutRejectData(policycode.CommandSettledProcesses.String(), map[string]any{"tool": gc.Invocation.Tool, "settled_processes": int64(settled.Count)})
}

func observeSSHRecovery(gc *oar.GuardContext, recoveries []confine.SSHRecoveryObservation, data map[string]any) {
	for _, sr := range recoveries {
		if sr.Cause == "" {
			continue
		}
		gc.Execution.SSHFailureCause = string(sr.Cause)
		gc.Execution.SSHStage = sr.Stage
		gc.Execution.SSHDestination = sr.Destination
		gc.Execution.SSHTrustPath = sr.TrustPath
		gc.Execution.SSHAgentSocket = sr.AgentSocket
		gc.Execution.SSHProbedPaths = append([]string(nil), sr.ProbedPaths...)
		gc.Execution.SSHClientIsNativeGit = sr.Client == "git"

		data["ssh_failure_cause"] = gc.Execution.SSHFailureCause
		data["ssh_client_is_native_git"] = gc.Execution.SSHClientIsNativeGit
		if sr.Stage != "" {
			data["ssh_stage"] = sr.Stage
		}
		if sr.Destination != "" {
			data["ssh_destination"] = sr.Destination
		}
		if sr.TrustPath != "" {
			data["ssh_trust_path"] = sr.TrustPath
		}
		if sr.AgentSocket != "" {
			data["ssh_agent_socket"] = sr.AgentSocket
		}
		if len(sr.ProbedPaths) > 0 {
			data["ssh_probed_paths"] = append([]string(nil), sr.ProbedPaths...)
		}
		return
	}
}

func observeGitTransport(gc *oar.GuardContext, transports []confine.GitTransportObservation, data map[string]any) {
	for _, tr := range transports {
		if tr.ExitCode == 0 || tr.Cause == "" {
			continue
		}
		gc.Execution.GitTransportCause = string(tr.Cause)
		gc.Execution.GitTransportStage = tr.Stage
		gc.Execution.GitTransportDestination = tr.Destination
		if tr.Port > 0 {
			gc.Execution.GitTransportPort = strconv.Itoa(int(tr.Port))
		}
		isLoopback := tr.Host != "" && egress.SyntacticLoopback(tr.Host) && tr.Port > 0
		gc.Execution.GitTransportLoopbackRetryable = tr.Cause == confine.GitTransportCauseEndpointDenied &&
			tr.PolicyReason == egressproxy.PolicyReasonLoopbackPortUngranted &&
			isLoopback
		gc.Execution.GitTransportPolicyReason = tr.PolicyReason
		gc.Execution.GitTransportErrorClass = tr.ErrorClass
		gc.Execution.GitTransportCommand = tr.Command
		gc.Execution.GitTransportExitCode = int64(tr.ExitCode)

		data["git_transport_cause"] = gc.Execution.GitTransportCause
		if tr.Stage != "" {
			data["git_transport_stage"] = tr.Stage
		}
		if tr.Destination != "" {
			data["git_transport_destination"] = tr.Destination
		}
		if gc.Execution.GitTransportPort != "" {
			data["git_transport_port"] = gc.Execution.GitTransportPort
		}
		if tr.PolicyReason != "" {
			data["git_transport_policy_reason"] = tr.PolicyReason
		}
		if tr.ErrorClass != "" {
			data["git_transport_error_class"] = tr.ErrorClass
		}
		if tr.Command != "" {
			data["git_transport_command"] = tr.Command
		}
		data["git_transport_exit_code"] = gc.Execution.GitTransportExitCode
		return
	}
}

// observeAccessReviews publishes the answers people gave about refused paths,
// and any reviews still awaiting an answer.
func observeAccessReviews(gc *oar.GuardContext, reviews []confine.AccessReview) {
	guidance := ""
	for _, review := range reviews {
		var paths *[]string
		switch {
		case review.Answer == confine.AccessApproved && review.Access == confine.AccessWrite:
			paths = &gc.Refusals.ApprovedWritePaths
		case review.Answer == confine.AccessApproved:
			paths = &gc.Refusals.ApprovedReadPaths
		case review.Answer == confine.AccessPending && review.Access == confine.AccessWrite:
			paths = &gc.Refusals.PendingWritePaths
		case review.Answer == confine.AccessPending:
			paths = &gc.Refusals.PendingReadPaths
		case review.Access == confine.AccessWrite:
			paths = &gc.Refusals.DeclinedWritePaths
		default:
			paths = &gc.Refusals.DeclinedReadPaths
		}
		*paths = appendUnique(*paths, review.Path)
		if review.Guidance != "" {
			guidance = review.Guidance
		}
	}
	data := map[string]any{"tool": gc.Invocation.Tool}
	if guidance != "" {
		data["user_guidance"] = guidance
	}
	gc.PutRejectData(policycode.SandboxAccessApproved.String(), data)
	gc.PutRejectData(policycode.SandboxAccessDeclined.String(), data)
	gc.PutRejectData(policycode.SandboxAccessPending.String(), data)
}

// observeSandboxRefusals publishes what the kernel refused, grouped by the
// capability whose rule would admit it. Refused paths carry the grant each
// layer's recovery would request, including eligible exact protected files.
func observeSandboxRefusals(gc *oar.GuardContext, refusals confine.SandboxRefusals) {
	for _, refusal := range refusals.Refusals {
		if folder := refusal.ProjectFolder; folder != nil {
			for _, made := range folder.Made {
				gc.Refusals.MadeProjectFolders = appendUnique(gc.Refusals.MadeProjectFolders, made)
			}
			if len(folder.Made) == 0 {
				gc.Refusals.RefusedProjectFolders = appendUnique(gc.Refusals.RefusedProjectFolders, refusal.Target)
			}
			gc.Refusals.UnfinishedClones = appendUnique(gc.Refusals.UnfinishedClones, folder.UnfinishedClone)
		}
		switch refusal.Recovery {
		case confine.RecoverCredentialStore:
			target := refusal.Target
			if target == "" {
				target = refusal.Grant
			}
			gc.Refusals.RefusedCredentialStorePaths = appendUnique(gc.Refusals.RefusedCredentialStorePaths, target)
		case confine.RecoverSocketPath:
			if refusal.OwnSocketReferenceAvailable {
				gc.Refusals.OwnSocketReferenceAvailable = true
				target := refusal.Grant
				if target == "" {
					target = refusal.Target
				}
				gc.Refusals.RefusedOwnSocketPaths = appendUnique(gc.Refusals.RefusedOwnSocketPaths, target)
				if refusal.OwnSocketReference != "" {
					gc.Refusals.OwnSocketReferences = appendUnique(gc.Refusals.OwnSocketReferences, refusal.OwnSocketReference)
				}
			} else {
				gc.Refusals.RefusedSocketPaths = appendUnique(gc.Refusals.RefusedSocketPaths, refusal.Grant)
			}
		case confine.RecoverOutboundPort:
			gc.Refusals.RefusedConnectPorts = appendUnique(gc.Refusals.RefusedConnectPorts, refusal.Port())
		case confine.RecoverLocalListen:
			if port := refusal.Port(); port == "0" {
				gc.Refusals.RefusedListenAnyPort = true
			} else {
				gc.Refusals.RefusedListenPorts = appendUnique(gc.Refusals.RefusedListenPorts, port)
			}
		case confine.RecoverProcessControl:
			gc.Refusals.RefusedSignals = append(gc.Refusals.RefusedSignals, refusal.Display())
		case confine.RecoverNestedSandbox:
			proc := refusal.Process
			if proc == "" {
				proc = "process"
			}
			gc.Refusals.RefusedNestedSandboxProcesses = appendUnique(gc.Refusals.RefusedNestedSandboxProcesses, proc)
		case confine.RecoverHostExecution:
			gc.Refusals.UnsandboxedRefusals = append(gc.Refusals.UnsandboxedRefusals, refusal.Display())
		case confine.RecoverWriteRoot, confine.RecoverReadPath, confine.RecoverNone:
			// Filesystem layers and their grants are grouped below.
		}
	}
	for _, path := range append(refusals.Paths(confine.AccessWrite), refusals.Paths(confine.AccessRead)...) {
		if path.Layer == confine.FloorProjectRule {
			gc.Refusals.RefusedRulePaths = appendUnique(gc.Refusals.RefusedRulePaths, path.Path)
			gc.Refusals.RefusedProjectRule, gc.Refusals.RefusedProjectRuleMessage, gc.Refusals.RefusedProjectRuleFile = path.ProjectRule.Named, path.ProjectRule.Message, path.ProjectRule.File
		}
		if path.Layer == confine.FloorPathRule {
			gc.Refusals.RefusedRulePaths = appendUnique(gc.Refusals.RefusedRulePaths, path.Path)
			gc.Refusals.RefusedPathRules = appendUnique(gc.Refusals.RefusedPathRules, path.PathRule)
		}
	}
	for _, path := range refusals.Paths(confine.AccessWrite) {
		if path.Layer == confine.FloorPathRule || path.Layer == confine.FloorProjectRule {
			continue
		}
		if path.Layer == confine.FloorRecoveryStore {
			gc.Refusals.RefusedRecoveryPaths = append(gc.Refusals.RefusedRecoveryPaths, path.Path)
			continue
		}
		if path.OneUseTempPath {
			gc.Refusals.RefusedOneUseTempPaths = appendUnique(gc.Refusals.RefusedOneUseTempPaths, path.Path)
			continue
		}
		if path.Grant == "" && path.Layer.Recovery().Terminal() {
			gc.Refusals.RefusedTerminalWritePaths = append(gc.Refusals.RefusedTerminalWritePaths, path.Path)
			continue
		}
		if path.Grant == "" {
			continue
		}
		gc.Refusals.RefusedWritePaths = append(gc.Refusals.RefusedWritePaths, path.Path)
		gc.Refusals.OrdinaryWritePaths = append(gc.Refusals.OrdinaryWritePaths, path.Path)
	}
	for _, path := range refusals.Paths(confine.AccessRead) {
		if path.Layer == confine.FloorPathRule || path.Layer == confine.FloorProjectRule {
			continue
		}
		if path.Layer == confine.FloorReadCredentialStore {
			gc.Refusals.RefusedCredentialStorePaths = appendUnique(gc.Refusals.RefusedCredentialStorePaths, path.Path)
			continue
		}
		if path.OneUseTempPath {
			gc.Refusals.RefusedOneUseTempPaths = appendUnique(gc.Refusals.RefusedOneUseTempPaths, path.Path)
			continue
		}
		if path.Grant == "" && path.Layer.Recovery().Terminal() {
			gc.Refusals.RefusedTerminalReadPaths = append(gc.Refusals.RefusedTerminalReadPaths, path.Path)
			continue
		}
		if path.Grant == "" {
			continue
		}
		gc.Refusals.RefusedReadPaths = append(gc.Refusals.RefusedReadPaths, path.Path)
	}
	gc.Refusals.RefusedWriteGrants = refusals.Grants(confine.AccessWrite)
	gc.Refusals.OrdinaryWriteGrants = gc.Refusals.RefusedWriteGrants
	gc.Refusals.RefusedReadGrants = refusals.Grants(confine.AccessRead)
}

func appendUnique(list []string, value string) []string {
	if value == "" || slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}

// RegisterWorktreeFacts compares the command's Git index capture only when a
// selected rule reads one of the facts ([OAR-FACT-9]).
func RegisterWorktreeFacts(ctx context.Context, gc *oar.GuardContext, snapshot indexwatch.Snapshot) {
	if gc == nil || !snapshot.Active() {
		return
	}
	var once sync.Once
	var compareErr error
	compare := func(target *oar.GuardContext) error {
		once.Do(func() {
			classify := confine.AgentPolicyClassifier(snapshot.Root())
			keep := func(abs string) bool {
				_, ok := classify(abs)
				return ok
			}
			result, err := snapshot.Stale(ctx, keep)
			compareErr = err
			target.Source.WorktreeStalePaths = result.Stale
			target.Source.WorktreeLeftoverPaths = result.Leftover
			target.Source.WorktreeConflictPaths = result.Conflicted
		})
		return compareErr
	}
	for _, fact := range []string{"worktree_stale_paths", "worktree_leftover_paths", "worktree_conflict_paths"} {
		gc.RegisterProvider("paintedwolf."+fact, compare)
	}
}

func ObserveSourceParsingFeedback(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil {
		return
	}
	if raised.HasCode(policycode.SyntaxCheckFindings) {
		gc.Source.SyntaxChecked = true
		gc.PutRejectData(policycode.SyntaxCheckFindings.String(), raised.FeedbackFor(policycode.SyntaxCheckFindings).Details)
	}
	if raised.HasCode(policycode.EditDidNotMatch) {
		gc.Source.EditUnmatched = true
		gc.PutRejectData(policycode.EditDidNotMatch.String(), joinedFeedback(raised, policycode.EditDidNotMatch))
	}
	if raised.HasCode(policycode.UnreadChangeReplaced) {
		gc.Source.UnreadChangeReplaced = true
		gc.PutRejectData(policycode.UnreadChangeReplaced.String(), joinedFeedback(raised, policycode.UnreadChangeReplaced))
	}
	if raised.HasCode(policycode.SaveRemainderLeft) {
		gc.Source.SaveRemainderLeft = true
		gc.PutRejectData(policycode.SaveRemainderLeft.String(), joinedFeedback(raised, policycode.SaveRemainderLeft))
	}
}

// joinedFeedback joins the lists of every item with the code, in order and
// without repeats. Other details are those of the first item.
func joinedFeedback(raised guidance.ToolResultFacts, code policycode.Code) map[string]any {
	details := maps.Clone(raised.FeedbackFor(code).Details)
	if details == nil {
		details = map[string]any{}
	}
	lists := map[string][]string{}
	for _, item := range raised.Feedback {
		if item.Code != code.String() {
			continue
		}
		for key, value := range item.Details {
			for _, entry := range stringList(value) {
				if !slices.Contains(lists[key], entry) {
					lists[key] = append(lists[key], entry)
				}
			}
		}
	}
	for key, list := range lists {
		details[key] = list
	}
	return details
}

func stringList(value any) []string {
	switch values := value.(type) {
	case []string:
		return values
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if entry, ok := value.(string); ok {
				out = append(out, entry)
			}
		}
		return out
	}
	return nil
}

// MintedCredentialSource identifies credential-issuing calls.
type MintedCredentialSource interface {
	MintedCredentialRule(action hitl.ProposedAction) (hitl.DetectionMatch, bool)
}

// SetMintedCredentialSource binds the live catalog reader during startup.
func (m *Service) SetMintedCredentialSource(source func() MintedCredentialSource) {
	if m != nil {
		m.mintedCredentials = source
	}
}

// SetRememberSecrets installs the sink for values a lens confirmed.
func (m *Service) SetRememberSecrets(fn secretmatch.RememberFunc) {
	if m != nil {
		m.rememberSecrets = fn
	}
}

// A matched minting rule supplies provenance for harvested credential values.
func (m *Service) ObserveMintedCredential(ctx context.Context, sess *api.Session, tool string, args map[string]any, output string) {
	if m == nil || m.mintedCredentials == nil || m.rememberSecrets == nil || sess == nil || output == "" {
		return
	}
	source := m.mintedCredentials()
	if source == nil {
		return
	}
	projectDir, err := m.workspace.SettingsPath(ctx, sess)
	if err != nil {
		return
	}
	hit, ok := source.MintedCredentialRule(hitl.ProposedAction{Scope: hitl.ActionScope{ProjectDir: projectDir,
		SessionID: sess.ID}, Invocation: hitl.ActionInvocation{Tool: tool,
		Args: args},
	})
	if !ok {
		return
	}
	values := secretharvest.RememberMinted(hit.RuleID, hit.RuleTitle, tool, output)
	if len(values) == 0 {
		return
	}
	m.rememberSecrets(sessiontree.Root(sess), values)
}

// ObserveEditorConfigMismatch publishes a tool-stated mismatch and its details
// to post-tool policy.
func ObserveEditorConfigMismatch(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.EditorconfigMismatch) {
		return
	}
	gc.Source.EditorConfigMismatch = true
	gc.PutRejectData(policycode.EditorconfigMismatch.String(), raised.FeedbackFor(policycode.EditorconfigMismatch).Details)
}

// ObserveGitNoRepositoryOnWriteLeg publishes a program's write-leg Git miss and
// the query that tells what changed in the folder.
func ObserveGitNoRepositoryOnWriteLeg(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.GitNoRepositoryOnWriteLeg) {
		return
	}
	gc.Source.GitNoRepositoryOnWriteLeg = true
	rootID, _ := raised.FeedbackFor(policycode.GitNoRepositoryOnWriteLeg).Details["root_id"].(string)
	gc.ObserveFileHistory(rootID, "")
}

// ObserveGitStashUnfinished publishes what an unfinished stash command did.
func ObserveGitStashUnfinished(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.GitStashUnfinished) {
		return
	}
	gc.PutRejectData(policycode.GitStashUnfinished.String(), raised.FeedbackFor(policycode.GitStashUnfinished).Details)
}

// ObserveSnapshotProgramRunning publishes what a snapshot program that has not
// exited has written to post-tool policy.
func ObserveSnapshotProgramRunning(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.SnapshotProgramRunning) {
		return
	}
	gc.PutRejectData(policycode.SnapshotProgramRunning.String(), raised.FeedbackFor(policycode.SnapshotProgramRunning).Details)
}

// ObserveLeftOut publishes the files that path rules kept built-in commands from reading.
func ObserveLeftOut(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil {
		return
	}
	for _, left := range raised.LeftOut {
		if left.Asks {
			gc.Refusals.LeftOutAsked = appendUnique(gc.Refusals.LeftOutAsked, left.Path)
		} else {
			gc.Refusals.LeftOutDenied = appendUnique(gc.Refusals.LeftOutDenied, left.Path)
		}
		gc.Refusals.LeftOutRules = appendUnique(gc.Refusals.LeftOutRules, left.Rule)
	}
	gc.Refusals.LeftOutMore = raised.LeftOutMore
}

// ObservePageNavigationPending publishes the document a page was still loading
// to post-tool policy.
func ObservePageNavigationPending(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.PageNavigationPending) {
		return
	}
	gc.PutRejectData(policycode.PageNavigationPending.String(), raised.FeedbackFor(policycode.PageNavigationPending).Details)
}

// ObserveGrepStoppedFiles publishes a program's stopped grep inputs to
// post-tool policy.
func ObserveGrepStoppedFiles(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.GrepStoppedFiles) {
		return
	}
	gc.PutRejectData(policycode.GrepStoppedFiles.String(), raised.FeedbackFor(policycode.GrepStoppedFiles).Details)
}

// ObserveRelatedCheck publishes the progress row a check did not decide to
// post-tool policy.
func ObserveRelatedCheck(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.VerifyRunRelated) {
		return
	}
	gc.PutRejectData(policycode.VerifyRunRelated.String(), raised.FeedbackFor(policycode.VerifyRunRelated).Details)
}

// ObserveLostVersion publishes the version file a program could not
// open because its bytes are not kept.
func ObserveLostVersion(gc *oar.GuardContext, lost *guidance.LostVersion) {
	if gc == nil || lost == nil {
		return
	}
	gc.PutRejectData(policycode.VersionFileNotRetained.String(), map[string]any{
		"path": lost.Path, "version_path": lost.VersionPath, "version_not_retained": true,
	})
}

// ObserveRowSecrets publishes the columns in which the host replaced a secret
// value to post-tool policy.
func ObserveRowSecrets(gc *oar.GuardContext, found rowsecrets.Found) {
	if gc == nil || len(found.References)+len(found.Masked) == 0 {
		return
	}
	gc.PutRejectData(policycode.RowSecretReplaced.String(), map[string]any{
		"row_secret_references": found.References, "row_secret_masks": found.Masked,
	})
}

// ObserveDatabaseLimitedFiles publishes the files a program's database
// statements left out at the resource limit to post-tool policy.
func ObserveDatabaseLimitedFiles(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.CommandDatabaseLimitedFiles) {
		return
	}
	gc.PutRejectData(policycode.CommandDatabaseLimitedFiles.String(), raised.FeedbackFor(policycode.CommandDatabaseLimitedFiles).Details)
}

// ObserveCommandEndedWithTurn publishes the statements that did not run after
// the row that ends or parks the turn.
func ObserveCommandEndedWithTurn(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.CommandEndedWithTurn) {
		return
	}
	gc.PutRejectData(policycode.CommandEndedWithTurn.String(), raised.FeedbackFor(policycode.CommandEndedWithTurn).Details)
}

// UnlistedValueObservations returns every distinct (relation, column)
// observation recorded for RECORDS_VALUE_UNKNOWN in raise order, keeping each
// observation's relation, column, and allowed values grouped together.
func UnlistedValueObservations(raised guidance.ToolResultFacts) []map[string]any {
	items := raised.FeedbackAll(policycode.RecordsValueUnknown)
	if len(items) == 0 {
		return nil
	}
	type columnKey struct{ relation, column string }
	seen := make(map[columnKey]bool, len(items))
	var out []map[string]any
	for _, item := range items {
		if len(item.Details) == 0 {
			continue
		}
		rel, _ := item.Details["database_relation"].(string)
		col, _ := item.Details["database_column"].(string)
		key := columnKey{relation: rel, column: col}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item.Details)
	}
	return out
}

// ObserveUnlistedValue publishes the closed column whose compared value left a
// records query without rows to post-tool policy.
func ObserveUnlistedValue(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil {
		return
	}
	observations := UnlistedValueObservations(raised)
	if len(observations) == 0 {
		return
	}
	gc.PutRejectData(policycode.RecordsValueUnknown.String(), observations[0])
}

// WebPageObservations returns every distinct host observation recorded for
// HTTP_REQUEST_WEB_PAGE in raise order.
func WebPageObservations(raised guidance.ToolResultFacts) []map[string]any {
	items := raised.FeedbackAll(policycode.HttpRequestWebPage)
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	var out []map[string]any
	for _, item := range items {
		host, _ := item.Details["host"].(string)
		if host != "" && seen[host] {
			continue
		}
		if host != "" {
			seen[host] = true
		}
		out = append(out, item.Details)
	}
	return out
}

// ObserveHTTPRequestWebPage publishes a web page http_request delivered and
// its details to post-tool policy.
func ObserveHTTPRequestWebPage(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.HttpRequestWebPage) {
		return
	}
	gc.Invocation.HTTPRequestWebPage = true
	observations := WebPageObservations(raised)
	if len(observations) == 0 {
		return
	}
	gc.PutRejectData(policycode.HttpRequestWebPage.String(), observations[0])
}

// ObserveHTTPRequestLoopbackOtherSession publishes loopback listener attribution
// when http_request reaches a port held by another session or a competing listener.
func ObserveHTTPRequestLoopbackOtherSession(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.HttpRequestLoopbackOtherSession) {
		return
	}
	gc.Invocation.HTTPRequestLoopbackOtherSession = true
	gc.PutRejectData(policycode.HttpRequestLoopbackOtherSession.String(), raised.FeedbackFor(policycode.HttpRequestLoopbackOtherSession).Details)
}

// ObserveGitChangeUnrecorded publishes a Git change that stands although the
// source history could not record it.
func ObserveGitChangeUnrecorded(gc *oar.GuardContext, raised guidance.ToolResultFacts) {
	if gc == nil || !raised.HasCode(policycode.GitChangeNotInHistory) {
		return
	}
	gc.Invocation.GitChangeUnrecorded = true
	gc.PutRejectData(policycode.GitChangeNotInHistory.String(), raised.FeedbackFor(policycode.GitChangeNotInHistory).Details)
}

// DeferredUnactivatedCount is how many of surfaceID's deferred tools this
// session has not loaded.
func (m *Service) DeferredUnactivatedCount(ctx context.Context, sessionID, surfaceID string) int64 {
	if m == nil || surfaceID == "" {
		return 0
	}
	rootCount := 1
	var sess *api.Session
	if m.sessionStore != nil && sessionID != "" {
		sess, _ = m.sessionStore.Get(ctx, sessionID)
		if sess != nil && m.workspace != nil {
			if roots, err := m.workspace.Roots(ctx, sess); err == nil {
				rootCount = len(roots)
			}
		}
	}
	prof := surface.TurnProfile{SurfaceID: surfaceID}
	if sess != nil && sess.Mode == api.SessionModeAsk {
		prof.SessionMode = sess.Mode
	}
	plan, err := surface.CompileToolPlan(prof, rootCount)
	if err != nil {
		return 0
	}
	deferred := plan.DeferredNames()
	active := m.loading.Active(sessionID)
	var n int64
	for _, name := range deferred {
		if !active[name] {
			n++
		}
	}
	return n
}

// ObserveDeferredUnactivated publishes the count for the session's turn surface.
func (m *Service) ObserveDeferredUnactivated(ctx context.Context, gc *oar.GuardContext, sessionID string) {
	if m == nil || gc == nil {
		return
	}
	surfaceID := m.surface.PromptTurnSurfaceID(sessionID)
	gc.SetDeferredUnactivated(m.DeferredUnactivatedCount(ctx, sessionID, surfaceID))
}
