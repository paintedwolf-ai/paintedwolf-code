package session

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// LocalNetworkCheckpointBroker is the single broker for local-network port
// authority (listen, loopback connect, and combined requests).
type LocalNetworkCheckpointBroker struct {
	Checkpoints       hitl.CheckpointManager
	Store             sessiontree.Reader
	Listen            *approvalstate.SandboxPortGrantRuntime
	Loopback          *approvalstate.SandboxPortGrantRuntime
	Provenance        LoopbackProvenanceResolver
	Authority         hitl.ApprovalGate
	ApprovalsDisabled   func(projectDir string) bool
	Posture             func(projectDir string) gate.Posture
	Authz               authzledger.Recorder
	DeniedLoopbackPorts func(ctx context.Context, sessionID string) []uint16
}

func (b *LocalNetworkCheckpointBroker) connectPortBlocked(ctx context.Context, sessionID string, ports []uint16) bool {
	if b == nil || b.DeniedLoopbackPorts == nil || len(ports) == 0 {
		return false
	}
	denied := b.DeniedLoopbackPorts(ctx, sessionID)
	if len(denied) == 0 {
		return false
	}
	for _, port := range ports {
		if slices.Contains(denied, port) {
			return true
		}
	}
	return false
}

// ListenGate returns a tools.LocalListenGate view backed by this broker.
func (b *LocalNetworkCheckpointBroker) ListenGate() tools.LocalListenGate {
	return localListenGateAdapter{b}
}

// LoopbackGate returns a tools.LoopbackConnectGate view backed by this broker.
func (b *LocalNetworkCheckpointBroker) LoopbackGate() tools.LoopbackConnectGate {
	return loopbackConnectGateAdapter{b}
}

type localListenGateAdapter struct{ b *LocalNetworkCheckpointBroker }

func (a localListenGateAdapter) Await(ctx context.Context, in tools.LocalListenAsk) (tools.LocalListenResult, error) {
	return a.b.AwaitListen(ctx, in)
}

func (a localListenGateAdapter) SessionListenGrant(ctx context.Context, sessionID, parentSessionID string) (bool, []uint16) {
	return a.b.SessionListenGrant(ctx, sessionID, parentSessionID)
}

type loopbackConnectGateAdapter struct{ b *LocalNetworkCheckpointBroker }

func (a loopbackConnectGateAdapter) Await(ctx context.Context, in tools.LoopbackConnectAsk) (tools.LoopbackConnectResult, error) {
	return a.b.AwaitLoopback(ctx, in)
}

func (a loopbackConnectGateAdapter) SessionLoopbackGrant(ctx context.Context, sessionID, parentSessionID string) (bool, []uint16) {
	return a.b.SessionLoopbackGrant(ctx, sessionID, parentSessionID)
}

func (b *LocalNetworkCheckpointBroker) posture(projectDir string) gate.Posture {
	if b.Posture == nil {
		return gate.DefaultPosture
	}
	return b.Posture(projectDir)
}

func (b *LocalNetworkCheckpointBroker) sessionProjectID(ctx context.Context, rootSessionID string) string {
	if b == nil || b.Store == nil || rootSessionID == "" {
		return ""
	}
	sess, err := b.Store.Get(ctx, rootSessionID)
	if err != nil || sess == nil {
		return ""
	}
	return strings.TrimSpace(sess.ProjectID)
}

// SessionListenGrant reports live listener authority for a session tree.
func (b *LocalNetworkCheckpointBroker) SessionListenGrant(ctx context.Context, sessionID, parentSessionID string) (bool, []uint16) {
	if b == nil || b.Listen == nil {
		return false, nil
	}
	_, rootSessionID, err := askSessionIDs(ctx, b.Store, sessionID, parentSessionID)
	if err != nil {
		return false, nil
	}
	return b.Listen.SessionPortsForProject(rootSessionID, b.sessionProjectID(ctx, rootSessionID))
}

// SessionLoopbackGrant reports live loopback-connect authority for a session tree.
func (b *LocalNetworkCheckpointBroker) SessionLoopbackGrant(ctx context.Context, sessionID, parentSessionID string) (bool, []uint16) {
	if b == nil || b.Loopback == nil {
		return false, nil
	}
	_, rootSessionID, err := askSessionIDs(ctx, b.Store, sessionID, parentSessionID)
	if err != nil {
		return false, nil
	}
	return b.Loopback.SessionPortsForProject(rootSessionID, b.sessionProjectID(ctx, rootSessionID))
}

func (b *LocalNetworkCheckpointBroker) listenAuthorized(rootSessionID, projectID string, ports []uint16) (bool, []uint16) {
	granted, covered := b.Listen.SessionPortsForProject(rootSessionID, projectID)
	return granted && portLeaseCovers(covered, ports), covered
}

func (b *LocalNetworkCheckpointBroker) loopbackAuthorized(rootSessionID, projectID string, ports []uint16) (bool, []uint16) {
	granted, covered := b.Loopback.SessionPortsForProject(rootSessionID, projectID)
	return granted && portLeaseCovers(covered, ports), covered
}

// AwaitListen reviews a listen-only local port request.
func (b *LocalNetworkCheckpointBroker) AwaitListen(ctx context.Context, in tools.LocalListenAsk) (tools.LocalListenResult, error) {
	var out tools.LocalListenResult
	if b == nil || b.Listen == nil {
		return out, nil
	}
	ports := append([]uint16(nil), in.Ports...)
	invokingSessionID, rootSessionID, err := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	if err != nil {
		return out, err
	}
	if b.connectPortBlocked(ctx, invokingSessionID, ports) {
		return tools.LoopbackConnectResult{Denied: true}, nil
	}
	if ok, covered := b.listenAuthorized(rootSessionID, in.ProjectID, ports); ok {
		return tools.LocalListenResult{Authorized: true, Ports: covered}, nil
	}
	if b.ApprovalsDisabled != nil && b.ApprovalsDisabled(in.ProjectDir) {
		if err := b.installAutoPortGrants(ctx, rootSessionID, in.ProjectID, in.ProjectDir, in.ToolCallID, []hitl.LocalPort{{AnyPort: true, Listen: true}}); err != nil {
			return out, err
		}
		return tools.LocalListenResult{Authorized: true}, nil
	}
	facts := gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran:   gate.ProducerApprovalRequest,
		CapabilityWidening: &gate.CapabilityWidening{
			Axes:  []string{gate.AxisLocalListen},
			Ports: ports,
		},
	}
	verdict, _ := gate.Evaluate(facts, b.posture(in.ProjectDir))
	if verdict != gate.Ask {
		if err := b.installAutoPortGrants(ctx, rootSessionID, in.ProjectID, in.ProjectDir, in.ToolCallID, hitl.LocalPortsFromDirections(true, ports, false, nil)); err != nil {
			return out, err
		}
		return tools.LocalListenResult{Authorized: true, Ports: ports}, nil
	}
	if b.Checkpoints == nil {
		return out, nil
	}
	key, err := approvalstate.PortAskKey(in.SecretPermission.Key(listenAxisKey))
	if err != nil {
		return out, err
	}
	resolved, err := awaitSandboxAsk(ctx, sandboxAskRequest{
		Gate: b.Listen, Checkpoints: b.Checkpoints, Authz: b.Authz,
		InvokingSessionID: invokingSessionID, Key: key, ToolCallID: in.ToolCallID,
		ProjectID: in.ProjectID, Tool: "local_listen",
		AskFamily: authzledger.AskFamilyLocalListen, CheckpointLabel: "local-listen",
		AlreadyAuthorized: func() bool {
			ok, _ := b.listenAuthorized(rootSessionID, in.ProjectID, ports)
			return ok
		},
		BuildCard: func() (sandboxAskCard, error) {
			return b.buildPortCard(ctx, localPortCardInput{
				SecretPermission: in.SecretPermission,
				ProjectID:        in.ProjectID,
				ProjectDir:       in.ProjectDir,
				ToolName:         in.ToolName,
				Command:          in.Command,
				ListenRequested:  true,
				ListenPorts:      ports,
			}, invokingSessionID, rootSessionID)
		},
	})
	if err != nil || !resolved.Answered {
		return tools.LocalListenResult{}, err
	}
	if resolved.AuthorizationSource == sandboxAskAuthExistingGrant {
		_, covered := b.listenAuthorized(rootSessionID, in.ProjectID, ports)
		return tools.LocalListenResult{Authorized: true, Ports: covered}, nil
	}
	return tools.LocalListenResult{
		Raised: resolved.Raised, Authorized: resolved.Authorized, Denied: resolved.Denied,
		DenialCause: resolved.DenialCause, ApprovalResolvedBy: resolved.ResolvedBy,
		SecretApproved: resolved.secretApprovedByCard(in.SecretPermission),
		Ports:          ports, UserGuidance: resolved.UserGuidance,
	}, nil
}

// AwaitLoopback reviews a connect-only local port request.
func (b *LocalNetworkCheckpointBroker) AwaitLoopback(ctx context.Context, in tools.LoopbackConnectAsk) (tools.LoopbackConnectResult, error) {
	var out tools.LoopbackConnectResult
	if b == nil || b.Loopback == nil {
		return out, nil
	}
	ports := append([]uint16(nil), in.Ports...)
	invokingSessionID, rootSessionID, err := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	if err != nil {
		return out, err
	}
	if b.connectPortBlocked(ctx, invokingSessionID, ports) {
		return tools.LoopbackConnectResult{Denied: true}, nil
	}
	if ok, covered := b.loopbackAuthorized(rootSessionID, in.ProjectID, ports); ok {
		return tools.LoopbackConnectResult{Authorized: true, Ports: covered}, nil
	}
	if b.ApprovalsDisabled != nil && b.ApprovalsDisabled(in.ProjectDir) {
		if err := b.installAutoPortGrants(ctx, rootSessionID, in.ProjectID, in.ProjectDir, in.ToolCallID, []hitl.LocalPort{{AnyPort: true, Connect: true}}); err != nil {
			return out, err
		}
		return tools.LoopbackConnectResult{Authorized: true}, nil
	}
	facts := gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran:   gate.ProducerApprovalRequest,
		CapabilityWidening: &gate.CapabilityWidening{
			Axes:        []string{gate.AxisLoopbackConnect},
			Ports:       ports,
			SelfSpawned: sessionOwnsPorts(ctx, b.Provenance, invokingSessionID, in.ProjectDir, ports),
		},
	}
	verdict, _ := gate.Evaluate(facts, b.posture(in.ProjectDir))
	if verdict != gate.Ask {
		return tools.LoopbackConnectResult{Authorized: true, Ports: ports, RequiresOwnedListener: facts.CapabilityWidening.SelfSpawned}, nil
	}
	if b.Checkpoints == nil {
		return out, nil
	}
	rawKey := in.SecretPermission.Key(loopbackAxisKey)
	var reservation string
	var reviewKeys []string
	if in.ReviewExecutionID != "" {
		reviewKeys = []string{"sandbox:" + authzledger.AskFamilyLoopbackConnect + ":" + rawKey}
		reservation = in.ReviewExecutionID + ":" + approvalstate.PortGrantKey(ports) + ":" + rawKey
		rawKey = reservation
	}
	key, err := approvalstate.PortAskKey(rawKey)
	if err != nil {
		return out, err
	}
	resolved, err := awaitSandboxAsk(ctx, sandboxAskRequest{
		Gate: b.Loopback, Checkpoints: b.Checkpoints, Authz: b.Authz,
		InvokingSessionID: invokingSessionID, Key: key, ToolCallID: in.ToolCallID, ReservationID: reservation, ReviewKeys: reviewKeys,
		ProjectID: in.ProjectID, Tool: "loopback_connect",
		AskFamily: authzledger.AskFamilyLoopbackConnect, CheckpointLabel: "loopback-connect",
		AlreadyAuthorized: func() bool {
			ok, _ := b.loopbackAuthorized(rootSessionID, in.ProjectID, ports)
			return ok
		},
		BuildCard: func() (sandboxAskCard, error) {
			return b.buildPortCard(ctx, localPortCardInput{
				SecretPermission: in.SecretPermission,
				ProjectID:        in.ProjectID,
				ProjectDir:       in.ProjectDir,
				ToolName:         in.ToolName,
				Command:          in.Command,
				ConnectRequested: true,
				ConnectPorts:     ports,
			}, invokingSessionID, rootSessionID)
		},
	})
	if err != nil || !resolved.Answered {
		return tools.LoopbackConnectResult{}, err
	}
	if resolved.AuthorizationSource == sandboxAskAuthExistingGrant {
		_, covered := b.loopbackAuthorized(rootSessionID, in.ProjectID, ports)
		return tools.LoopbackConnectResult{Authorized: true, Ports: covered}, nil
	}
	return tools.LoopbackConnectResult{
		InvocationOnly: resolved.OptionID == localPortOnceOption,
		Raised:         resolved.Raised, Authorized: resolved.Authorized, Denied: resolved.Denied,
		DenialCause: resolved.DenialCause, ApprovalResolvedBy: resolved.ResolvedBy,
		SecretApproved: resolved.secretApprovedByCard(in.SecretPermission),
		Ports:          ports, UserGuidance: resolved.UserGuidance,
	}, nil
}

// AwaitCombined implements tools.LocalNetworkGate.
func (b *LocalNetworkCheckpointBroker) AwaitCombined(ctx context.Context, in tools.LocalNetworkAsk) (tools.LocalNetworkResult, error) {
	var out tools.LocalNetworkResult
	if b == nil || b.Listen == nil || b.Loopback == nil {
		return out, nil
	}
	invokingSessionID, rootSessionID, err := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	if err != nil {
		return out, err
	}
	listenPorts := append([]uint16(nil), in.ListenPorts...)
	connectPorts := append([]uint16(nil), in.ConnectPorts...)
	listenOK, _ := b.listenAuthorized(rootSessionID, in.ProjectID, listenPorts)
	loopbackOK, _ := b.loopbackAuthorized(rootSessionID, in.ProjectID, connectPorts)
	if listenOK && loopbackOK {
		return tools.LocalNetworkResult{Authorized: true}, nil
	}
	if b.connectPortBlocked(ctx, invokingSessionID, connectPorts) {
		return tools.LocalNetworkResult{Denied: true}, nil
	}
	if b.ApprovalsDisabled != nil && b.ApprovalsDisabled(in.ProjectDir) {
		if err := b.installAutoPortGrants(ctx, rootSessionID, in.ProjectID, in.ProjectDir, in.ToolCallID, []hitl.LocalPort{{AnyPort: true, Listen: true, Connect: true}}); err != nil {
			return out, err
		}
		return tools.LocalNetworkResult{Authorized: true}, nil
	}

	selfSpawned := len(connectPorts) > 0
	for _, cp := range connectPorts {
		if sessionOwnsPorts(ctx, b.Provenance, invokingSessionID, in.ProjectDir, []uint16{cp}) {
			continue
		}
		selfSpawned = false
		break
	}

	facts := gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran:   gate.ProducerApprovalRequest,
		CapabilityWidening: &gate.CapabilityWidening{
			Axes:        combinedPortAxes(),
			Ports:       append(append([]uint16(nil), listenPorts...), connectPorts...),
			SelfSpawned: selfSpawned,
		},
	}
	verdict, _ := gate.Evaluate(facts, b.posture(in.ProjectDir))
	if verdict != gate.Ask {
		if err := b.installAutoPortGrants(ctx, rootSessionID, in.ProjectID, in.ProjectDir, in.ToolCallID, hitl.LocalPortsFromDirections(true, listenPorts, false, nil)); err != nil {
			return out, err
		}
		derived := selfSpawned && !loopbackOK
		return tools.LocalNetworkResult{Authorized: true, ListenPorts: listenPorts, ConnectPorts: connectPorts, ConnectRequiresOwnedListener: derived}, nil
	}

	if b.Checkpoints == nil {
		return out, nil
	}
	key, err := approvalstate.PortAskKey(in.SecretPermission.Key(localNetworkAxisKey))
	if err != nil {
		return out, err
	}
	resolved, err := awaitSandboxAsk(ctx, sandboxAskRequest{
		Gate: b.Listen, Checkpoints: b.Checkpoints, Authz: b.Authz,
		ReviewKeys:        []string{"sandbox:" + authzledger.AskFamilyLocalListen + ":" + in.SecretPermission.Key(listenAxisKey), "sandbox:" + authzledger.AskFamilyLoopbackConnect + ":" + in.SecretPermission.Key(loopbackAxisKey)},
		InvokingSessionID: invokingSessionID, Key: key, ToolCallID: in.ToolCallID,
		ProjectID: in.ProjectID, Tool: "local_network",
		AskFamily: authzledger.AskFamilyLocalListen, CheckpointLabel: "local-network",
		AlreadyAuthorized: func() bool {
			lOK, _ := b.listenAuthorized(rootSessionID, in.ProjectID, listenPorts)
			cOK, _ := b.loopbackAuthorized(rootSessionID, in.ProjectID, connectPorts)
			return lOK && cOK
		},
		BuildCard: func() (sandboxAskCard, error) {
			return b.buildPortCard(ctx, localPortCardInput{
				SecretPermission: in.SecretPermission,
				ProjectID:        in.ProjectID,
				ProjectDir:       in.ProjectDir,
				ToolName:         in.ToolName,
				Command:          in.Command,
				ListenRequested:  true,
				ListenPorts:      listenPorts,
				ConnectRequested: true,
				ConnectPorts:     connectPorts,
			}, invokingSessionID, rootSessionID)
		},
	})
	if err != nil || !resolved.Answered {
		return tools.LocalNetworkResult{}, err
	}
	if resolved.AuthorizationSource == sandboxAskAuthExistingGrant {
		return tools.LocalNetworkResult{Authorized: true}, nil
	}
	return tools.LocalNetworkResult{
		Raised: resolved.Raised, Authorized: resolved.Authorized, Denied: resolved.Denied,
		DenialCause: resolved.DenialCause, ApprovalResolvedBy: resolved.ResolvedBy,
		SecretApproved: resolved.secretApprovedByCard(in.SecretPermission),
		UserGuidance:   resolved.UserGuidance,
	}, nil
}

func combinedPortAxes() []string {
	return []string{gate.AxisLocalListen, gate.AxisLoopbackConnect}
}

type localPortCardInput struct {
	SecretPermission *hitl.SecretPermission
	ProjectID        string
	ProjectDir       string
	ToolName         string
	Command          string
	ListenRequested  bool
	ListenPorts      []uint16
	ConnectRequested bool
	ConnectPorts     []uint16
}

func (b *LocalNetworkCheckpointBroker) buildPortCard(
	ctx context.Context,
	in localPortCardInput,
	invokingSessionID, rootSessionID string,
) (sandboxAskCard, error) {
	summary := sandboxAskCommandSummary(in.Command)
	subjects := hitl.LocalPortsFromDirections(in.ListenRequested, in.ListenPorts, in.ConnectRequested, in.ConnectPorts)

	args := map[string]any{}
	var axes []string
	toolKey := "local_network"
	switch {
	case in.ListenRequested && in.ConnectRequested:
		args["listen_ports"] = listenPortInts(in.ListenPorts)
		args["connect_ports"] = listenPortInts(in.ConnectPorts)
		axes = combinedPortAxes()
	case in.ListenRequested:
		toolKey = "local_listen"
		args["listen_ports"] = listenPortInts(in.ListenPorts)
		axes = []string{gate.AxisLocalListen}
	default:
		toolKey = "loopback_connect"
		args["connect_ports"] = listenPortInts(in.ConnectPorts)
		axes = []string{gate.AxisLoopbackConnect}
	}

	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: toolKey, Args: args},
		Scope: hitl.ActionScope{
			ProjectID:     in.ProjectID,
			ProjectDir:    in.ProjectDir,
			SessionID:     invokingSessionID,
			RootSessionID: rootSessionID,
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.ContainedForAction(hitl.ActionConfineInputs{
				ProjectID:            in.ProjectID,
				Roots:                projectRoots(in.ProjectDir),
				LocalListen:          in.ListenRequested,
				LocalListenPorts:     in.ListenPorts,
				LoopbackConnect:      in.ConnectRequested,
				LoopbackConnectPorts: in.ConnectPorts,
			}),
		},
	}

	options := portAuthorityLadder(action, subjects)
	decision := capabilityWideningDecisionWithPosture(b.posture(in.ProjectDir), axes...)
	options = append(options, hitl.QuietOptions(action, decision, nil, func(key string) bool {
		if b.Authority == nil {
			return false
		}
		_, live := b.Authority.AskQuietLive(action.Scope.ChatSession(), key)
		return live
	})...)
	targets := make([]hitl.ApprovalTarget, 0, len(subjects))
	var leads []string
	seenLeads := map[string]struct{}{}
	for _, lp := range subjects {
		target := hitl.ApprovalTarget{
			Kind:    api.ApprovalTargetKindLocalPort,
			Label:   lp.TargetLabel(),
			Details: lp.TargetDetails(),
		}
		var holderPorts []uint16
		if port, ok := lp.Number(); ok {
			holderPorts = []uint16{port}
		}
		if part := applyPortHolderDetails(ctx, b.Provenance, invokingSessionID, in.ProjectDir, holderPorts, &target); part != "" {
			if _, dup := seenLeads[part]; !dup {
				seenLeads[part] = struct{}{}
				leads = append(leads, part)
			}
		}
		targets = append(targets, target)
	}

	title, actionLabel, impact, who, ifWrong, allowLine, consequenceCode := localPortCardCopy(in.ListenRequested, in.ConnectRequested)
	primary, cited, reasons := hitl.PresentDecision(decision)
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectLocalPort, Title: title, Targets: targets,
	}, hitl.ApprovalPresentation{
		Action: actionLabel, Tool: strings.TrimSpace(in.ToolName), Command: summary,
		Lead:            strings.Join(leads, " "),
		Impact:          impact,
		Who:             who,
		IfWrong:         ifWrong,
		AllowLine:       allowLine,
		Gate:            primary,
		Cited:           cited,
		ConsequenceBand: string(api.ConsequenceBandStandard),
		ConsequenceCode: consequenceCode,
	}, reasons, options, hitl.FaceContext{})
	if err != nil {
		return sandboxAskCard{}, toolrejection.ApprovalPlanInvalid()
	}
	return composeSandboxSecretCard(sandboxAskCard{Action: action, Title: title, Plan: plan, Decision: decision}, in.SecretPermission)
}

func localPortCardCopy(listen, connect bool) (title, actionLabel, impact, who, ifWrong, allowLine, consequenceCode string) {
	switch {
	case listen && connect:
		return "Allow local network use",
			"Local server and local connections",
			hitl.LocalListenWhat + " " + hitl.LoopbackConnectWhat,
			hitl.WhoAgentCommand,
			hitl.LocalListenIfWrong + " " + hitl.LoopbackConnectIfWrong,
			hitl.LocalListenAllowLine + "; " + hitl.LoopbackConnectAllowLine,
			string(api.ConsequenceCodeLocalListen)
	case listen:
		return "Allow a local server",
			"Local server",
			hitl.LocalListenWhat,
			hitl.WhoAgentCommand,
			hitl.LocalListenIfWrong,
			hitl.LocalListenAllowLine,
			string(api.ConsequenceCodeLocalListen)
	default:
		return "Allow a local service connection",
			"Local service connection",
			hitl.LoopbackConnectWhat,
			hitl.WhoAgentAction,
			hitl.LoopbackConnectIfWrong,
			hitl.LoopbackConnectAllowLine,
			string(api.ConsequenceCodeLoopbackConnect)
	}
}

// sessionOwnsPorts reports whether every requested port is exclusively served
// by this session across loopback families, by holder observation or a kernel
// exclusion that covers what cannot be read. An unnarrowed, unproven, or shared
// port is never owned.
func sessionOwnsPorts(ctx context.Context, provenance LoopbackProvenanceResolver, invokingSessionID, projectDir string, ports []uint16) bool {
	observer, ok := provenance.(ExactSessionListener)
	if !ok || invokingSessionID == "" || len(ports) == 0 || ctx.Err() != nil {
		return false
	}
	for _, p := range ports {
		if p == 0 || provenance.HeldByOther(ctx, invokingSessionID, projectDir, p) {
			return false
		}
		id4, owned4, err4 := observer.ObserveSessionListener(ctx, invokingSessionID, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), p))
		id6, owned6, err6 := observer.ObserveSessionListener(ctx, invokingSessionID, netip.AddrPortFrom(netip.IPv6Loopback(), p))
		if err4 != nil || err6 != nil || ctx.Err() != nil {
			return false
		}
		if (id4 != "" && !owned4) || (id6 != "" && !owned6) {
			return false
		}
		if (!owned4 || id4 == "") && (!owned6 || id6 == "") {
			return false
		}
	}
	return true
}

// Empty port sets mean unrestricted ports on both asks and leases.
func portLeaseCovers(covered, ports []uint16) bool {
	if len(covered) == 0 {
		return true
	}
	if len(ports) == 0 {
		return false
	}
	set := make(map[uint16]struct{}, len(covered))
	for _, p := range covered {
		set[p] = struct{}{}
	}
	for _, p := range ports {
		if _, ok := set[p]; !ok {
			return false
		}
	}
	return true
}

// listenPortInts converts for JSON args and target details.
func listenPortInts(ports []uint16) []int {
	out := make([]int, 0, len(ports))
	for _, p := range ports {
		out = append(out, int(p))
	}
	return out
}

func (b *LocalNetworkCheckpointBroker) installAutoPortGrants(
	ctx context.Context,
	rootSessionID, projectID, projectDir, toolCallID string,
	ports []hitl.LocalPort,
) error {
	if b == nil || b.Authority == nil || strings.TrimSpace(rootSessionID) == "" {
		return nil
	}
	now := time.Now().UTC()
	for _, lp := range ports {
		lpCopy := lp
		grant := hitl.ApprovalGrant{
			ID:            hitl.ApprovalGrantID(hitl.ApprovalGrantScopeChat, hitl.ApprovalGrantCategoryLocalPort, lpCopy.Pattern(), rootSessionID, projectID, hitl.ApprovalGrantWitness{}, nil),
			Scope:         hitl.ApprovalGrantScopeChat,
			Predicate:     hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: lpCopy.Pattern(), LocalPort: &lpCopy},
			ChatSessionID: rootSessionID,
			ProjectID:     projectID,
			ProjectDir:    projectDir,
			Title:         hitl.TitleAllowForThisChat,
			Coverage:      lpCopy.Coverage(),
			GrantedAt:     now,
			ExpiresWhen:   hitl.ExpiresWhenChatDeleted,
			ReaskWhen:     "a port or direction outside this grant is needed",
			Source:        "auto",
		}
		if _, err := b.Authority.ApplyGrant(grant); err != nil {
			return err
		}
		b.persistAutoChatGrant(ctx, toolCallID, grant)
	}
	return nil
}

func (b *LocalNetworkCheckpointBroker) persistAutoChatGrant(ctx context.Context, toolCallID string, grant hitl.ApprovalGrant) {
	if b == nil || b.Checkpoints == nil {
		return
	}
	recorder, ok := b.Checkpoints.(interface {
		RecordChatGrant(context.Context, string, hitl.ApprovalGrant) error
	})
	if !ok {
		return
	}
	sourceID := "auto"
	if id := strings.TrimSpace(toolCallID); id != "" {
		sourceID = "auto:" + id
	}
	_ = recorder.RecordChatGrant(ctx, sourceID, grant)
}
