package toolexecution

import (
	"maps"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/tools"
)

func (e *Boundary) preInvokePolicyContext(
	tool, profileID string,
	args map[string]any,
	tc tools.ToolContext,
	confReq confine.Request,
) platform.PolicyContext {
	policyEval := platform.PolicyContext{
		Row:                             tc.Invocation.Row,
		NativeInputs:                    tc.Invocation.NativeInputs,
		ProfileID:                       profileID,
		ToolAccess:                      tc.Turn.ToolAccess,
		ToolName:                        tool,
		ToolArgs:                        args,
		PathArguments:                   tc.Invocation.PathArguments,
		EntryFiles:                      EntryApprovalFiles(tool, args, tc),
		ResolvedFiles:                   ResolvedApprovalFiles(tool, args, tc),
		NativePathTargets:               invocationTargets(tool, args, tc.Invocation),
		ApprovedFileAccess:              append([]pathgrant.Path(nil), tc.Files.ApprovedFileAccess...),
		HostResources:                   append([]string(nil), tc.Host.HostResources...),
		HostResourceFamilies:            append([]string(nil), tc.Host.HostResourceFamilies...),
		ProjectID:                       tc.Identity.ProjectID,
		ProjectDir:                      tc.ActiveRootPath(),
		Folders:                         tc.RuleFolders(),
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
	}
	if tc.Invocation.NativeOperation != nil {
		policyEval.NativeOperation = tc.Invocation.NativeOperation
		policyEval.BoundStages = tc.Invocation.NativeStages
		policyEval.ActionEntry = tc.Invocation.ActionEntry
	}
	if e.Metadata.registry != nil {
		if meta, ok := e.Metadata.registry.Meta(tool); ok {
			policyEval.ApprovalCategory = meta.ApprovalCategory
			policyEval.ApprovalSubject = meta.ApprovalSubject
		}
	}
	return policyEval
}
