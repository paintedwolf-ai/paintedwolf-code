package toolexecution

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// ProgramFrame pins attribution and addressed trees from the host invocation.
// It carries no grants: people, confinement, revision and content-review owners
// must still admit each reached effect. ActorID comes from the host's captured
// invocation, never curator/debug metadata or a model-supplied argument.
type ProgramFrame struct{ lifetime *programFrameLifetime }

type programFrameFacts struct {
	parent      toolcontract.OperationInvocation
	identity    tools.InvocationIdentity
	roots       map[string]programRoot
	workerRoot  string
	scratch     string
	databaseDir string
	databases   *workspace.Frame
	surfaceID   string
}

func canonicalVirtualDatabaseDir(tc tools.ToolContext) string {
	if tc.Host.Databases == nil {
		return ""
	}
	volume := filepath.VolumeName(tc.Host.SessionScratchDir)
	if volume == "" {
		for _, r := range tc.Source.Roots {
			if !r.Outside {
				volume = filepath.VolumeName(r.Path)
				if volume != "" {
					break
				}
			}
		}
	}
	return volume + string(filepath.Separator) + "@" + tc.Host.Databases.Namespace()
}

type programRoot struct {
	root   projectroot.RootRef
	branch sourcebranch.ID
}

// FreezeProgramFrame captures immutable attribution before any child starts.
// The host resolves its actor and project/session identity before calling this.
func FreezeProgramFrame(ctx context.Context, parent toolcontract.OperationInvocation, tc tools.ToolContext, model ProgramModelInvocation, admission *toolcontract.ProgramMemory) (ProgramFrame, error) {
	if err := parent.Validate(); err != nil {
		return ProgramFrame{}, err
	}
	if parent.Kind != toolcontract.ProgramChildInvocation || tc.Identity.ToolCallID == "" || parent.SessionID != tc.Identity.SessionID || parent.Scope.ProjectID != tc.Identity.ProjectID {
		return ProgramFrame{}, fmt.Errorf("program frame requires matching host session, project and initiating call")
	}
	lifetime, err := captureProgramModel(ctx, parent, tc, model, admission)
	if err != nil {
		return ProgramFrame{}, err
	}
	complete := false
	defer func() {
		if !complete {
			lifetime.close()
		}
	}()
	lifetime.facts = programFrameFacts{parent: parent, identity: tc.Identity, roots: map[string]programRoot{}, workerRoot: tc.Source.WorkerBranchRoot, surfaceID: tc.Turn.TurnSurfaceID}
	if parent.Scope.RootID == "" && len(tc.Source.Roots) == 0 && tc.Source.WorkerBranchRoot == "" {
		if dbDir := canonicalVirtualDatabaseDir(tc); dbDir != "" && parent.Scope.Directory == dbDir {
			lifetime.facts.databaseDir = dbDir
			lifetime.facts.databases = tc.Host.Databases
		} else if tc.Files.ResolveProtectedAttachment != nil && tc.Host.SessionScratchDir != "" {
			lifetime.facts.scratch = tc.Host.SessionScratchDir
		}
	}
	frame := ProgramFrame{lifetime: lifetime}
	for _, root := range tc.Source.Roots {
		if root.ID == "" || root.Path == "" {
			return ProgramFrame{}, fmt.Errorf("program frame requires addressed root identity")
		}
		if _, exists := frame.lifetime.facts.roots[root.ID]; exists {
			return ProgramFrame{}, fmt.Errorf("duplicate addressed program root")
		}
		branch, err := tc.SourceBranch(root.ID)
		if err != nil {
			return ProgramFrame{}, err
		}
		frame.lifetime.facts.roots[root.ID] = programRoot{root: root, branch: branch}
	}
	if err := frame.validateScope(parent.Scope, tc); err != nil {
		return ProgramFrame{}, err
	}
	complete = true
	return frame, nil
}

func (f ProgramFrame) validateScope(scope toolcontract.OperationScope, tc tools.ToolContext) error {
	end, err := f.beginUse()
	if err != nil {
		return err
	}
	defer end()
	if err := f.alive(); err != nil {
		return err
	}
	if scope.Kind != f.lifetime.facts.parent.Scope.Kind || scope.ProjectID != f.lifetime.facts.parent.Scope.ProjectID {
		return fmt.Errorf("program scope changed")
	}
	if scope.Kind == toolcontract.SessionOperationScope {
		return nil
	}
	if scratch := f.lifetime.facts.scratch; scratch != "" {
		if scope.RootID == "" && scope.BranchID == "" && tc.Host.SessionScratchDir == scratch &&
			confine.WithinSessionDirectory(scope.Directory, scratch) {
			return nil
		}
		return fmt.Errorf("program scratch directory changed")
	}
	if dbDir := f.lifetime.facts.databaseDir; dbDir != "" {
		if scope.RootID == "" && scope.BranchID == "" &&
			tc.Host.Databases != nil && tc.Host.Databases == f.lifetime.facts.databases &&
			canonicalVirtualDatabaseDir(tc) == dbDir && scope.Directory == dbDir {
			return nil
		}
		return fmt.Errorf("program database directory changed")
	}
	pinned, ok := f.lifetime.facts.roots[scope.RootID]
	if !ok {
		return fmt.Errorf("program root was not captured")
	}
	branch, err := tc.SourceBranch(scope.RootID)
	if err != nil {
		return err
	}
	if branch != pinned.branch || scope.BranchID != branch.String() {
		return fmt.Errorf("program source branch changed")
	}
	for _, root := range tc.Source.Roots {
		if root.ID == scope.RootID && root == pinned.root {
			return nil
		}
	}
	return fmt.Errorf("program addressed root changed")
}

// ChildContext creates fresh one-call state while retaining the actual outer
// model call for checkpoints and ledger correlation. ExecutionID is a distinct
// host action identity, never placed in ToolCallID. The binder must next perform
// effect admission using the frozen typed inputs before invoking an owner.
func (f ProgramFrame) ChildContext(ctx context.Context, definition toolcontract.OperationDefinition, child toolcontract.OperationInvocation, tc tools.ToolContext) (tools.ToolContext, error) {
	if definition.Digest() == "" {
		return tools.ToolContext{}, fmt.Errorf("program child requires frozen operation definition")
	}
	facts := definition.ReadOnlyFacts()
	if facts.CatalogDigest != child.CatalogDigest {
		return tools.ToolContext{}, fmt.Errorf("program child catalog changed")
	}
	return f.childContext(ctx, facts.Identity, facts.Contract, child, tc)
}

func (f ProgramFrame) childContext(ctx context.Context, name string, contract toolcontract.Contract, child toolcontract.OperationInvocation, tc tools.ToolContext) (tools.ToolContext, error) {
	end, err := f.beginUse()
	if err != nil {
		return tools.ToolContext{}, err
	}
	defer end()
	if err := ctx.Err(); err != nil {
		return tools.ToolContext{}, err
	}
	if err := child.Validate(); err != nil {
		return tools.ToolContext{}, err
	}
	if f.lifetime.facts.parent.Identity.ProgramID == "" || child.Kind != toolcontract.ProgramChildInvocation || child.Identity.ProgramID != f.lifetime.facts.parent.Identity.ProgramID || child.ActorID != f.lifetime.facts.parent.ActorID || child.SessionID != f.lifetime.facts.parent.SessionID || child.CatalogDigest != f.lifetime.facts.parent.CatalogDigest {
		return tools.ToolContext{}, fmt.Errorf("program child attribution changed")
	}
	if err := f.validateScope(child.Scope, tc); err != nil {
		return tools.ToolContext{}, err
	}
	if err := f.validateHostContext(ctx, tc); err != nil {
		return tools.ToolContext{}, err
	}
	return freshProgramOwnerContext(name, contract, child.Identity.ExecutionID, child.Scope.ProjectID, child.SessionID, tc), nil
}

func (f ProgramFrame) validateHostContext(ctx context.Context, tc tools.ToolContext) error {
	end, err := f.beginUse()
	if err != nil {
		return err
	}
	defer end()
	if err := f.alive(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if tc.Identity != f.lifetime.facts.identity || tc.Source.WorkerBranchRoot != f.lifetime.facts.workerRoot || tc.Turn.TurnSurfaceID != f.lifetime.facts.surfaceID {
		return fmt.Errorf("program host attribution changed")
	}
	return tools.ValidateWorkerBranch(ctx, tc)
}

func freshProgramOwnerContext(name string, contract toolcontract.Contract, executionID, projectID, sessionID string, tc tools.ToolContext) tools.ToolContext {
	parent := tc
	tc.BeginInvocation()
	tc.Local.LocalListenGranted = false
	tc.Local.LocalListenPorts = nil
	tc.Local.LoopbackConnectGranted = false
	tc.Local.LoopbackConnectPorts = nil
	tc.Local.OwnedLoopbackPorts = nil
	tc.Socket = tools.InvocationSocket{}
	tc.Direct = tools.InvocationDirect{}
	tc.Files.GrantedWriteRoots = nil
	tc.Effects.Out = nil
	tc.Effects.CanonicalArgs = nil
	tc.Effects.RequestedArgs = nil
	// Carry call-level approved capability grants onto child steps whose
	// contract accepts them, since declarations are reviewed once per call.
	if contract.Supports(toolcontract.CapabilityLocalListen) && parent.Local.LocalListenGranted {
		tc.Local.LocalListenGranted = true
		tc.Local.LocalListenPorts = append([]uint16(nil), parent.Local.LocalListenPorts...)
	}
	if contract.Supports(toolcontract.CapabilityLoopbackConnect) {
		if parent.Local.LoopbackConnectGranted {
			tc.Local.LoopbackConnectGranted = true
			tc.Local.LoopbackConnectPorts = append([]uint16(nil), parent.Local.LoopbackConnectPorts...)
		}
		if len(parent.Local.OwnedLoopbackPorts) > 0 {
			tc.Local.OwnedLoopbackPorts = append([]uint16(nil), parent.Local.OwnedLoopbackPorts...)
		}
	}
	if contract.Supports(toolcontract.CapabilitySocket) || contract.SocketArg != "" {
		tc.Socket = parent.Socket
		if tc.Socket.SocketCapabilityRuntime != nil && tc.Socket.SocketActionDigest != "" && len(tc.Socket.SocketGrants) > 0 {
			childPermit := hitl.EffectPermitIdentity{SessionID: sessionID, ToolCallID: tc.Identity.ToolCallID, ExecutionID: executionID}
			for _, grant := range tc.Socket.SocketGrants {
				tc.Socket.SocketCapabilityRuntime.IssuePermit(tc.ChatSessionID(), childPermit, tc.Socket.SocketActionDigest, grant)
			}
		}
	}
	if contract.Supports(toolcontract.CapabilityDirectIP) && parent.Direct.DirectIPAuthorized {
		tc.Direct = parent.Direct
		if tc.Direct.DirectIPCapabilityRuntime != nil && tc.Direct.DirectIPActionDigest != "" {
			tc.Direct.DirectIPCapabilityRuntime.IssuePermit(
				hitl.EffectPermitIdentity{SessionID: sessionID, ToolCallID: tc.Identity.ToolCallID, ExecutionID: executionID},
				tc.Direct.DirectIPActionDigest,
				tc.Direct.DirectIPRequestDigest,
				tc.Direct.DirectIPConfineDigest,
			)
		}
	}
	if parent.HasExecutionApproval() && (contract.Supports(toolcontract.CapabilityHostExecution) ||
		contract.Supports(toolcontract.CapabilityProcessControl) ||
		contract.Supports(toolcontract.CapabilityCredentialStore)) {
		tc.InheritExecutionApproval(parent, executionID)
	}
	tc.InheritHostObservation(parent)
	if len(parent.Files.ControlPlanePermits) > 0 {
		tc.Files.ControlPlanePermits = append([]*confine.ControlPlanePermit(nil), parent.Files.ControlPlanePermits...)
	}
	if len(parent.Files.PolicyWriteGrants) > 0 {
		tc.Files.PolicyWriteGrants = append([]confine.ProtectedPathGrant(nil), parent.Files.PolicyWriteGrants...)
	}
	if len(parent.Files.ApprovedFileAccess) > 0 {
		tc.Files.ApprovedFileAccess = append([]pathgrant.Path(nil), parent.Files.ApprovedFileAccess...)
	}
	tc.Files.ProgramReads = parent.Files.ProgramReads
	tc.Files.OutputApproval = parent.Files.OutputApproval
	if len(parent.Files.ExplicitWriteTargets) > 0 {
		tc.Files.ExplicitWriteTargets = append([]tools.ExplicitWriteTarget(nil), parent.Files.ExplicitWriteTargets...)
	}
	tc.Invocation = tools.Invocation{ID: executionID, ProjectID: projectID, SessionID: sessionID, MessageID: tc.Identity.MessageID, ToolCallID: tc.Identity.ToolCallID, ToolName: name, ActionEntry: tc.Invocation.ActionEntry, ContractDigest: contract.Digest(), Contract: contract}
	return tc
}
