package tools

import "github.com/lycaon/lycaon/internal/confine"

// BeginInvocation clears inherited reviews and opens one-call capability state.
func (tc *ToolContext) BeginInvocation() {
	tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = false, false, false
	tc.Execution.executionPermit = nil
	tc.Execution.currentActionReview = nil
	tc.Effects.Secrets = nil
	tc.Files.ApprovedFileAccess = nil
	tc.Files.PreparedFileAccess = nil
	tc.Files.PolicyWriteGrants = nil
	tc.Execution.ProcessReview = nil
	tc.Files.FileChangeReview = nil
	tc.Files.contentReviews = &contentReviews{}
}

// InheritExecutionApproval carries call-level approved execution authority
// onto a child step within the same reviewed program call.
func (tc *ToolContext) InheritExecutionApproval(parent ToolContext) {
	if !parent.HasExecutionApproval() {
		return
	}
	tc.Execution.ProcessControl = parent.Execution.ProcessControl
	tc.Execution.CredentialStore = parent.Execution.CredentialStore
	tc.Execution.HostExecution = parent.Execution.HostExecution
	tc.Execution.executionPermit = parent.Execution.executionPermit
}

// HTTPRequestEgressAttribution builds the confine.EgressCommand shared by
// pre-run egress review and in-run hop admission of an http_request call.
func HTTPRequestEgressAttribution(tctx ToolContext) confine.EgressCommand {
	return confine.EgressCommand{
		SessionID:     tctx.Identity.SessionID,
		RootSessionID: tctx.ChatSessionID(),
		ProjectID:     tctx.Identity.ProjectID,
		ProjectDir:    tctx.ActiveRootPath(),
		ToolCallID:    tctx.Identity.ToolCallID,
		Image:         "http_request",
		ToolName:      "http_request",
		ActionID:      tctx.EffectActionID(),
	}
}

// CommandEgressIdentity builds the confine.EgressCommand shared by pre-run
// egress review and in-run command launches so both evaluate identical
// attribution and detection facts.
func CommandEgressIdentity(tctx ToolContext, toolName, commandLine string) confine.EgressCommand {
	identity := confine.EgressCommand{
		OwnedLoopbackPorts: append([]uint16(nil), tctx.Local.OwnedLoopbackPorts...),
		SessionID:          tctx.Identity.SessionID,
		RootSessionID:      tctx.ChatSessionID(),
		ProjectID:          tctx.Identity.ProjectID,
		ProjectDir:         tctx.ActiveRootPath(),
		ToolCallID:         tctx.Identity.ToolCallID,
		ActionID:           tctx.EffectActionID(),
		ToolName:           toolName,
		CommandLine:        commandLine,
	}
	if tctx.Files.PackageExecution != nil {
		identity.DeclaredHosts = append([]string(nil), tctx.Files.PackageExecution.AllowedHosts...)
		identity.ReducedPackageExecution = true
	}
	return identity
}
