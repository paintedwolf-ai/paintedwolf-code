package toolexecution

import (
	"maps"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func (e *Boundary) preInvokePolicyContext(
	tool, profileID string,
	args map[string]any,
	tc tools.ToolContext,
	confReq confine.Request,
) platform.PolicyContext {
	policyEval := platform.PolicyContext{
		NativeInputs:                    tc.Invocation.NativeInputs,
		ProfileID:                       profileID,
		ToolAccess:                      tc.Turn.ToolAccess,
		ToolName:                        tool,
		ToolArgs:                        args,
		PathArguments:                   tc.Invocation.PathArguments,
		ResolvedFiles:                   ResolvedApprovalFiles(tool, args, tc),
		NativePathTargets:               nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation),
		ApprovedFileAccess:              append([]pathgrant.Path(nil), tc.Files.ApprovedFileAccess...),
		HostResources:                   append([]string(nil), tc.Host.HostResources...),
		HostResourceFamilies:            append([]string(nil), tc.Host.HostResourceFamilies...),
		ProjectID:                       tc.Identity.ProjectID,
		ProjectDir:                      tc.ActiveRootPath(),
		SessionID:                       tc.Identity.SessionID,
		ActionID:                        tc.EffectActionID(),
		ParentSessionID:                 tc.Identity.ParentSessionID,
		RootSessionID:                   tc.ChatSessionID(),
		ConfineRequest:                  confReq,
		SocketGrants:                    append([]confine.SocketGrant(nil), tc.Socket.SocketGrants...),
		SocketScopes:                    maps.Clone(tc.Socket.SocketScopes),
		AuthorizedSocketDigests:         append([]string(nil), tc.Socket.AuthorizedSocketDigests...),
		AuthorizedExecutionCapabilities: tc.AuthorizedExecutionCapabilities(args, confReq),
		CurrentActionReview:             tc.CurrentActionReview(args, confReq),
		AuthorizedDirectIP:              tc.Direct.DirectIPAuthorized,
		DirectIPRequested:               tc.Direct.DirectIPRequested,
		DirectIPVisibility:              directIPVisibility(tc.Direct.DirectIPRequested),
		DeclaredDestinations:            append([]string(nil), tc.Direct.DirectIPDeclared...),
		PackageExecution:                tc.Files.PackageExecution,
		WritesUnread:                    writesUnread(tool, tc),
	}
	if tc.Invocation.NativeOperation != nil {
		policyEval.NativeOperation = tc.Invocation.NativeOperation
		policyEval.BoundStages = tc.Invocation.NativeStages
		policyEval.EntryTool = tc.Invocation.EntryTool
	}
	if e.Metadata.registry != nil && hitl.CatalogOperationFor(policyEval.NativeOperation) == nil {
		if meta, ok := e.Metadata.registry.Meta(tool); ok {
			policyEval.ApprovalCategory = meta.ApprovalCategory
			policyEval.ApprovalSubject = meta.ApprovalSubject
		}
	}
	return policyEval
}

// writesUnread reports a call that starts a program whose writes the host
// cannot read before it runs: an external launch or a terminal. A program
// entry is asked about at the launches it reaches.
func writesUnread(tool string, tc tools.ToolContext) bool {
	if tc.Execution.DeclaredReadOnly {
		return false
	}
	if op := tc.Invocation.NativeOperation; op != nil {
		return op.Command() == toolcontract.ExternalLaunchForm()
	}
	return tool == toolcontract.ToolTerminalOpen
}
