package tools

import (
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// BeginInvocation clears inherited reviews and opens one-call capability state.
func (tc *ToolContext) BeginInvocation() {
	tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = false, false, false
	tc.Execution.executionPermit = nil
	tc.Execution.currentActionReview = nil
	tc.Effects.Secrets = nil
	tc.Files.ApprovedFileAccess = nil
	tc.Files.WrittenReads = newWrittenReads()
	tc.Files.PreparedFileAccess = nil
	tc.Files.ExplicitWriteTargets = nil
	tc.Files.StandingWriteRoots = nil
	tc.Files.PolicyWriteGrants = nil
	tc.Execution.ProcessReview = nil
	tc.Files.FileChangeReview = nil
	tc.Files.contentReviews = &contentReviews{}
}

// LivePathGrants returns active path grants from the live source when wired,
// falling back to any explicit grants attached to tc.
func (tc ToolContext) LivePathGrants() []pathgrant.Path {
	if tc.Files.PathGrantsSource != nil {
		return tc.Files.PathGrantsSource(tc.ChatSessionID(), strings.TrimSpace(tc.Identity.ProjectID))
	}
	return slices.Clone(tc.Files.PathGrants)
}

// WrittenReads holds files a command was approved to write with a one-shot
// approval, allowing the same command to read them back until the command ends.
type WrittenReads struct {
	mu    sync.Mutex
	paths []pathgrant.Path
}

func newWrittenReads() *WrittenReads { return &WrittenReads{} }

// OpenWritten records that this command was approved to write path, so it may
// also read that file back until the command ends.
func (r *WrittenReads) OpenWritten(path string) {
	if r == nil {
		return
	}
	canonical := pathgrant.Canonical(path)
	if canonical == "" {
		return
	}
	entry := pathgrant.Path{Path: canonical, Access: pathgrant.AccessRead}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.ContainsFunc(r.paths, entry.Equal) {
		r.paths = append(r.paths, entry)
	}
}

// AdoptWrittenReads adds files written by this command to ApprovedFileAccess.
func (f *InvocationFiles) AdoptWrittenReads() {
	r := f.WrittenReads
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.paths) == 0 {
		return
	}
	access := slices.Clone(f.ApprovedFileAccess)
	for _, entry := range r.paths {
		if !slices.ContainsFunc(access, entry.Equal) {
			access = append(access, entry)
		}
	}
	f.ApprovedFileAccess = access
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
