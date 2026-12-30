package tools

import "github.com/lycaon/lycaon/internal/confine"

// BeginInvocation clears inherited reviews and opens one-call capability state.
func (tc *ToolContext) BeginInvocation() {
	tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = false, false, false
	tc.Execution.executionPermit = nil
	tc.Execution.observesHost = false
	tc.Execution.HostListing = newHostListing()
	tc.Execution.currentActionReview = nil
	tc.Effects.Secrets = nil
	tc.Files.ApprovedFileAccess = nil
	tc.Files.PreparedFileAccess = nil
	tc.Files.ExplicitWriteTargets = nil
	tc.Files.StandingWriteRoots = nil
	tc.Files.PolicyWriteGrants = nil
	tc.Execution.ProcessReview = nil
	tc.Files.FileChangeReview = nil
	tc.Files.contentReviews = &contentReviews{}
}

// InheritExecutionApproval issues a child step of the same reviewed program
// call its own one-use permit for the call's approved execution authority,
// bound to the child's execution and the reviewed launch boundary.
func (tc *ToolContext) InheritExecutionApproval(parent ToolContext, executionID string) {
	if !parent.HasExecutionApproval() {
		return
	}
	reviewed := parent.Execution.executionPermit
	reviewed.mu.Lock()
	defer reviewed.mu.Unlock()
	tc.Execution.ProcessControl = parent.Execution.ProcessControl
	tc.Execution.CredentialStore = parent.Execution.CredentialStore
	tc.Execution.HostExecution = parent.Execution.HostExecution
	tc.Execution.executionPermit = &executionPermit{
		session: reviewed.session, call: reviewed.call, action: executionID, boundary: reviewed.boundary,
		processControl: reviewed.processControl, credentialStore: reviewed.credentialStore, hostExecution: reviewed.hostExecution,
		stage: true,
	}
}

// InheritHostObservation lets a step of a reviewed call see what the call's
// approved process control covers, and share what the call may list. It carries
// no authority to signal.
func (tc *ToolContext) InheritHostObservation(parent ToolContext) {
	tc.Execution.observesHost = parent.ObservesHostProcesses()
	tc.Execution.HostListing = parent.Execution.HostListing
}

// ObservesHostProcesses reports whether this call's approval covers processes
// the session did not start.
func (tc ToolContext) ObservesHostProcesses() bool {
	permit := tc.Execution.executionPermit
	return tc.Execution.observesHost || permit != nil && permit.processControl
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
