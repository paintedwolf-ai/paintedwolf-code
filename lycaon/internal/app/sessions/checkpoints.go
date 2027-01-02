package sessions

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/endpointprobe"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckpointDependencies defines inputs for wiring checkpoints and brokers.
type CheckpointDependencies struct {
	Database         *db.Store
	Directory        string
	Sessions         *store.Repositories
	EventsOutbox     *eventoutbox.Outbox
	EventPublisher   *events.Publisher
	Security         *security.Runtime
	Execution        execution.Runtime
	SettingsService  *settings.Service
	RegisterRecovery func(bootrecovery.Entry) error
	Resources        ResourceTracker
}

type unlockRecorder struct{}

func (unlockRecorder) RecordUnlockTx(ctx context.Context, tx *sql.Tx, projectID string, unlock presence.Unlock) error {
	return secretcap.RecordUnlock(ctx, tx, projectID, unlock)
}

// WireCheckpoints wires checkpoints, grant runtimes, brokers, and decisions.
func (r *Runtime) WireCheckpoints(ctx context.Context, deps CheckpointDependencies) error {
	if deps.Security.Authority == nil {
		return fmt.Errorf("authz: capturer required before checkpoint manager wiring")
	}
	checkpointStore := hitl.NewSQLStore(deps.Database)
	checkpointStore.SetEventOutbox(deps.EventsOutbox)
	checkpointStore.ShowFurtherDecisionTx = store.ShowFurtherDecisionTx
	checkpointMgr := hitl.NewCheckpoints(checkpointStore, deps.EventPublisher, deps.Security.Authority.Recorder)
	deps.Resources.Track("checkpoint-expiries", 25, checkpointMgr.StopExpiryTimers)
	checkpointMgr.Sessions.SetSessionAdmission(r.Manager.Chats.Gate.WithSessionTreeAdmission)
	checkpointMgr.Presence.SetVaultUnlock(deps.Security.Presence, deps.Security.Unlocks, unlockRecorder{})
	deps.Execution.Host.Executor.Secrets.SetPresenceAvailable(checkpointMgr.Presence.PresenceAvailable)
	checkpointMgr.Sessions.SetCheckpointWaitObserver(r.Manager.Runner.Clocks.Wait)

	var authzRec authzledger.Recorder = deps.Security.Authority.Recorder
	if deps.Execution.Host != nil {
		deps.Execution.Host.Authority.SetAuthzRecorder(authzRec)
	}
	r.Checkpoints = checkpointMgr
	r.ReviewSkips = hitl.NewContentReviewSkips(deps.Database)
	r.Manager.Coordinator.Nudging.DoomLoop.SetReviewIntentResolver(checkpointMgr.ApprovalReviewIntent)
	r.Manager.Coordinator.Nudging.DoomLoop.SetOutsideStateResolver(outsideState{
		queries: db.New(deps.Database), sessions: deps.Sessions.Sessions, files: r.Manager.Verification,
	}.read)
	r.Manager.Stops.SetCheckpointStop(checkpointMgr)
	r.Manager.Observations.SetExecutionCheckpoints(checkpointMgr)
	deps.Execution.Host.Authority.SetCheckpointManager(ctx, checkpointMgr)

	writeRootRT := approvalstate.NewSandboxPathGrantRuntime()
	r.SandboxWriteRoot = writeRootRT
	r.Manager.SetSandboxPathGrantRuntime(writeRootRT)
	readPathRT := approvalstate.NewSandboxPathGrantRuntime()
	r.SandboxReadPath = readPathRT
	pathSource, ok := deps.Execution.Host.Authority.ApprovalGate().(hitl.PathGrantReader)
	if !ok {
		return fmt.Errorf("authz: approval gate %T does not implement PathGrantReader", deps.Execution.Host.Authority.ApprovalGate())
	}
	r.ApprovalGate = deps.Execution.Host.Authority.ApprovalGate()
	writeRootRT.SetPathGrantsSource(pathSource.PathGrants, pathgrant.AccessWrite)
	readPathRT.SetPathGrantsSource(pathSource.PathGrants, pathgrant.AccessRead)
	deps.Execution.Host.Executor.Boundary.SetPathGrantsSource(pathSource.PathGrants)
	ruleSource, ok := r.ApprovalGate.(hitl.PathRuleReader)
	if !ok {
		return fmt.Errorf("authz: approval gate %T does not implement PathRuleReader", r.ApprovalGate)
	}
	deps.Execution.Host.Executor.Boundary.SetPathRulesSource(ruleSource.PathRules)
	placeSource, ok := r.ApprovalGate.(hitl.PersonalPlaceReader)
	if !ok {
		return fmt.Errorf("authz: approval gate %T does not implement PersonalPlaceReader", r.ApprovalGate)
	}
	deps.Execution.Host.Executor.Boundary.SetPersonalPlacesSource(placeSource.ClosedPersonalPlaces)
	r.Manager.Profiles.SetPersonalPlaces(placeSource.ClosedPersonalPlaces)
	grantStore, ok := deps.Execution.Host.Authority.ApprovalGate().(hitl.CapabilityGrantStore)
	if !ok {
		return fmt.Errorf("authz: approval gate %T does not implement CapabilityGrantStore", deps.Execution.Host.Authority.ApprovalGate())
	}
	writeRootRT.SetGrantStore(grantStore)
	readPathRT.SetGrantStore(grantStore)
	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	r.SandboxListen = listenRT
	r.Manager.SetSandboxListenRuntime(listenRT)
	loopbackRT := approvalstate.NewSandboxPortGrantRuntime()
	r.SandboxLoopback = loopbackRT
	r.Manager.SetSandboxLoopbackRuntime(loopbackRT)
	portSource, ok := deps.Execution.Host.Authority.ApprovalGate().(hitl.PortGrantReader)
	if !ok {
		return fmt.Errorf("authz: approval gate %T does not implement PortGrantReader", deps.Execution.Host.Authority.ApprovalGate())
	}
	listenRT.SetPortGrantsSource(portSource.PortGrants, approvalstate.PortDirectionListen)
	loopbackRT.SetPortGrantsSource(portSource.PortGrants, approvalstate.PortDirectionConnect)
	loopbackProv := session.NewLoopbackProvenance(ctx)
	r.Manager.SetLoopbackProvenance(loopbackProv)
	r.loopbackProvenance, r.Endpoints = loopbackProv, endpointprobe.New()
	releaseOwnedLoopback := confine.SetOwnedLoopbackResolver(ownedLoopbackResolver(loopbackProv, deps.Execution.Host.Authority.ApprovalPosture))
	deps.Resources.Track("owned-loopback-observation", 22, releaseOwnedLoopback)

	if err := registerSessionGrantLifecycle(r, deps); err != nil {
		return err
	}
	if err := r.wireCredentialFiles(ctx, deps); err != nil {
		return err
	}
	wireCredentialObservations(r.Manager, deps.Security.Fingerprinter, deps.Security.Matcher, deps.Security.Harvest)
	deps.Execution.Host.Executor.Secrets.SetSecretExposureSource(func(c context.Context, chatSessionID string) (bool, error) {
		return deps.Sessions.Evidence.SessionSecretExposure(c, chatSessionID)
	})
	deps.Execution.Host.Executor.Secrets.SetUntrustedIngestionSource(func(c context.Context, chatSessionID string) (bool, error) {
		return deps.Sessions.Evidence.SessionUntrustedContentResult(c, chatSessionID)
	})
	deps.Execution.Host.Executor.Network.SetSessionHostLedger(deps.Sessions.Evidence)

	sensitiveDests, err := approvals.LoadMergedConsequenceBandPaths(deps.Directory)
	if err != nil {
		return fmt.Errorf("consequence-band paths: %w", err)
	}
	deriver := checkpointConsequenceDeriver{dests: sensitiveDests}
	deps.Execution.Host.Executor.Approvals.SetConsequenceDeriver(deriver)
	locations, err := sensitivepath.Load(
		sensitivepath.Bundled(),
		sensitivepath.Dir(filepath.Join(deps.Directory, "ask-triggers")),
	)
	if err != nil {
		// A refused device overlay leaves the bundled locations standing; only
		// a bundled catalog that cannot load stops the host.
		slog.WarnContext(ctx, "device sensitive locations refused", "error", err)
		if locations, err = sensitivepath.Load(sensitivepath.Bundled()); err != nil {
			return fmt.Errorf("sensitive locations: %w", err)
		}
	}
	deps.Execution.Host.Authority.SetSensitiveLocations(locations)
	var protectedPathsFn func() []string
	if locations != nil {
		protectedPathsFn = locations.ProtectedPaths
	}
	releaseProtectedPaths := sourcescope.RegisterProtectedObservationPathsSource(protectedPathsFn)
	deps.Resources.Track("protected-observation-paths", 23, releaseProtectedPaths)
	writeBroker := &session.WriteRootCheckpointBroker{
		Checkpoints:       r.Checkpoints,
		Store:             deps.Sessions.Sessions,
		Runtime:           writeRootRT,
		ReadRuntime:       readPathRT,
		Consequence:       deriver,
		Authority:         deps.Execution.Host.Authority.ApprovalGate(),
		ApprovalsDisabled: deps.Execution.Host.Authority.ApprovalsDisabled,
		Posture:           deps.Execution.Host.Authority.ApprovalPosture,
		Locations:         locations,
		Authz:             authzRec,
	}
	deps.Execution.Host.Commands.SetSandboxWriteRootGate(writeBroker)
	r.Manager.Profiles.SessionWriteRoots = writeBroker.SessionWriteRoots
	localNetBroker := &session.LocalNetworkCheckpointBroker{
		Checkpoints:       r.Checkpoints,
		Store:             deps.Sessions.Sessions,
		Listen:            listenRT,
		Loopback:          loopbackRT,
		Provenance:        loopbackProv,
		Authority:         deps.Execution.Host.Authority.ApprovalGate(),
		ApprovalsDisabled: deps.Execution.Host.Authority.ApprovalsDisabled,
		Posture:           deps.Execution.Host.Authority.ApprovalPosture,
		Authz:             authzRec,
	}
	deps.Execution.Host.Authority.SetSandboxListenGate(localNetBroker.ListenGate())
	deps.Execution.Host.Authority.SetSandboxLoopbackGate(localNetBroker.LoopbackGate())
	deps.Execution.Host.Authority.SetLocalNetworkGate(localNetBroker)
	toolApprovalRT := wireAskSpamGuards(r, deps.Execution.Host.Authority)
	if deps.SettingsService != nil {
		if err := deps.Security.BuildExceptional(ctx, deps.Execution.Host.Executor.Capabilities, deps.SettingsService.Approvals, grantStore, deps.Execution.Host.Authority.ApprovalsDisabled, r.Manager.Resources, deps.Security.Authority.Recorder, r.Manager.Chats.Protection.SetDirectIPReconstructHook); err != nil {
			return err
		}
		sockets := deps.Security.Sockets
		deps.Resources.Track("socket-capability-references", 26, func(context.Context) error { sockets.Close(); return nil })
	}
	if err := wireToolApprovalCheckpointHooks(ctx, checkpointMgr, toolApprovalRT, r.Invocations, deps.RegisterRecovery); err != nil {
		return err
	}

	r.Decisions = sessiondecisions.NewSQL(deps.Database)
	r.Manager.SetDecisionStore(r.Decisions)
	return nil
}

func wireAskSpamGuards(r *Runtime, authority *toolhost.AuthorityServices) *approvalstate.ToolApprovalCoalesce {
	toolApprovalRT := approvalstate.NewToolApprovalCoalesce()
	r.Manager.SetToolApprovalCoalesce(toolApprovalRT)
	authority.SetToolApprovalCoalesce(toolApprovalRT)
	gateRepeatRT := approvalstate.NewGateRepeatLedger()
	r.Manager.SetGateRepeatLedger(gateRepeatRT)
	authority.SetGateRepeatLedger(gateRepeatRT)
	r.GateRepeat = gateRepeatRT
	return toolApprovalRT
}

type invocationTerminalChecker interface {
	AllToolCallsEnded(ctx context.Context, sessionID string, toolCallIDs []string) (bool, error)
}

func wireToolApprovalCheckpointHooks(ctx context.Context, mgr *hitl.Checkpoints, toolApprovalRT *approvalstate.ToolApprovalCoalesce, invocations any, registerRecovery func(bootrecovery.Entry) error) error {
	// Native approval authority restores against the host's aggregate state
	// ledger, sized from the frozen command catalog.
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return err
	}
	hostState, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return err
	}
	mgr.Authority.SetNativeAuthorityAdmission(hostState)
	if checker, ok := invocations.(invocationTerminalChecker); ok && checker != nil {
		mgr.SetInvocationTerminalCheck(checker.AllToolCallsEnded)
	}
	mgr.Authority.SetToolApprovalTerminalHook(func(chatSessionID, grantKey, checkpointID string, _ api.CheckpointStatus) {
		toolApprovalRT.ClearPending(chatSessionID, grantKey, checkpointID)
	})
	mgr.Authority.SetToolApprovalRestoreHook(func(row hitl.StoredCheckpoint) {
		chat, _ := row.Payload["coalesce_chat"].(string)
		if strings.TrimSpace(chat) == "" {
			chat = row.SessionID
		}
		key, _ := row.Payload["coalesce_grant_key"].(string)
		joined := 1
		switch value := row.Payload["joined_count"].(type) {
		case int:
			joined = value
		case float64:
			joined = int(value)
		}
		var ids []string
		if values, ok := row.Payload["joined_tool_call_ids"].([]any); ok {
			for _, value := range values {
				if id, ok := value.(string); ok {
					ids = append(ids, id)
				}
			}
		}
		toolApprovalRT.RestorePending(chat, key, row.ID, joined, ids)
	})
	if registerRecovery != nil {
		if err := registerRecovery(bootrecovery.Entry{
			Name:  "pending-checkpoints",
			Kind:  bootrecovery.KindReconcile,
			Phase: bootrecovery.PhaseBuild,
			After: []string{"tool-invocations"},
			Run:   mgr.RestorePending,
		}); err != nil {
			return fmt.Errorf("register pending checkpoint recovery: %w", err)
		}
		return nil
	}
	if err := mgr.RestorePending(ctx); err != nil {
		return fmt.Errorf("restore pending checkpoints: %w", err)
	}
	return nil
}

func registerSessionGrantLifecycle(r *Runtime, deps CheckpointDependencies) error {
	if err := r.Manager.Resources.RegisterCleanup("approval-run", 50, func(_ context.Context, sessionID string) error {
		deps.Execution.Host.Authority.ReleaseSessionRun(sessionID)
		r.SandboxReadPath.ReleaseRun(sessionID)
		return nil
	}); err != nil {
		return err
	}
	if err := r.Manager.Resources.RegisterDisposal("approvals", 50, func(_ context.Context, sessionID string) error {
		deps.Execution.Host.Authority.ForgetSessionAuthorization(sessionID)
		r.SandboxReadPath.ForgetSession(sessionID)
		return nil
	}); err != nil {
		return err
	}
	return r.Manager.Resources.RegisterCleanup("harvested-secrets", 53, func(_ context.Context, sessionID string) error {
		if deps.Security.Harvest != nil {
			deps.Security.Harvest.Forget(sessionID)
		}
		return nil
	})
}

type checkpointConsequenceDeriver struct {
	dests approvals.ConsequenceBandPaths
}

func (d checkpointConsequenceDeriver) ToolApproval(detectionLevel string, secretScreenHit bool) (api.ConsequenceBand, api.ConsequenceCode) {
	bi := approvals.BandInput{
		Kind:            string(api.CheckpointKindToolApproval),
		DetectionLevel:  detectionLevel,
		SecretScreenHit: secretScreenHit,
	}
	if approvals.BandFor(bi, d.dests) != api.ConsequenceBandHighRisk {
		return "", ""
	}
	return api.ConsequenceBandHighRisk, approvals.ConsequenceCode(bi, d.dests)
}

func (d checkpointConsequenceDeriver) WriteRoot(proposedWriteRoot string) (api.ConsequenceBand, api.ConsequenceCode) {
	bi := approvals.BandInput{
		Kind:              string(api.CheckpointKindToolApproval),
		ProposedWriteRoot: proposedWriteRoot,
	}
	if approvals.BandFor(bi, d.dests) != api.ConsequenceBandHighRisk {
		return "", ""
	}
	return api.ConsequenceBandHighRisk, approvals.ConsequenceCode(bi, d.dests)
}
