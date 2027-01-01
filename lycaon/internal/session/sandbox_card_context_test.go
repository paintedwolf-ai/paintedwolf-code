package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type cardContextProvenance struct {
	fixedProvenance
	t     *testing.T
	want  context.Context
	calls int
}

func (p *cardContextProvenance) IsSessionOwned(ctx context.Context, _, _ string, _ uint16) (bool, ProvenanceEvidence) {
	p.t.Helper()
	if ctx != p.want {
		p.t.Error("approval card replaced the invoking operation context")
	}
	p.calls++
	return false, ProvenanceEvidence{}
}

func TestApprovalCardsKeepInvokingContextForHolderObservations(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &cardContextProvenance{t: t, want: ctx}
	broker := &LocalNetworkCheckpointBroker{Provenance: p}
	_, err := broker.buildPortCard(ctx, localPortCardInput{
		ProjectDir: t.TempDir(), ListenRequested: true, ListenPorts: []uint16{8000},
	}, "child", "root")
	testutil.FailErr(t, "build listen card", err)
	_, err = broker.buildPortCard(ctx, localPortCardInput{
		ProjectDir: t.TempDir(), ConnectRequested: true, ConnectPorts: []uint16{8001},
	}, "child", "root")
	testutil.FailErr(t, "build loopback card", err)
	_, err = broker.buildPortCard(ctx, localPortCardInput{
		ProjectDir: t.TempDir(), ListenRequested: true, ListenPorts: []uint16{8002}, ConnectRequested: true, ConnectPorts: []uint16{8003},
	}, "child", "root")
	testutil.FailErr(t, "build local network card", err)
	if p.calls != 4 {
		t.Fatalf("observed %d port holders, want all four", p.calls)
	}
}

type attributionRuleSource struct{ rules []settings.ApprovalRule }

func (s attributionRuleSource) RuleLayers(context.Context, string) settings.ApprovalRuleLayers {
	return settings.ApprovalRuleLayers{Device: s.rules}
}

type attributionCheckpoints struct {
	unusedWriteRootCheckpoints
	suppressed bool
	status     api.CheckpointStatus
	resolvedBy string
	reason     string
	requested  int
}

func (c *attributionCheckpoints) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return c.suppressed, nil
}

func (c *attributionCheckpoints) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.requested++
	return &hitl.CheckpointResponse{CheckpointID: "cp-attribution", Status: api.CheckpointStatusPending}, nil
}

func (c *attributionCheckpoints) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	res := &hitl.DecisionResult{
		Approved: c.status == api.CheckpointStatusApproved,
		Comments: c.reason,
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-attribution",
		Status:       c.status,
		ResolvedBy:   c.resolvedBy,
		Result:       res,
	}, nil
}

func TestWriteRootAndReadPathDenialCauseAttribution(t *testing.T) {
	t.Run("approval_rule_denied", assertBrokerRuleDenialAttribution)
	t.Run("control_plane_policy_denied", assertBrokerControlPlaneDenialAttribution)
	t.Run("human_nonhuman_prior_and_expired_attribution", assertBrokerHumanAndExpiredAttribution)
}

func assertBrokerRuleDenialAttribution(t *testing.T) {
	denyRoot := filepath.Join(fspath.CanonicalPath(t.TempDir()), "blocked-write")
	denyWriteRule := settings.ApprovalRule{
		Category: settings.ApprovalCategoryPath,
		Pattern:  denyRoot,
		Effect:   settings.ApprovalEffectDeny,
		Source: settings.ApprovalRuleSource{
			Scope:  settings.ApprovalRuleScopeDevice,
			PackID: "acme/policy",
			UnitID: "approvals/rules/deny-write-root",
		},
	}

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	readRule := settings.ApprovalRule{
		Category: settings.ApprovalCategoryPath,
		Pattern:  "*.pem",
		Effect:   settings.ApprovalEffectDeny,
		Source: settings.ApprovalRuleSource{
			Scope:  settings.ApprovalRuleScopeDevice,
			PackID: "acme/policy",
			UnitID: "approvals/rules/deny-pem-read",
		},
	}
	sources := settingstest.EmptySources()
	sources.ApprovalRules = attributionRuleSource{rules: []settings.ApprovalRule{readRule}}
	authority := settings.NewRuleApprovalGate(store, sources)

	broker := &WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
		Authority:   authority,
		Posture:     func(string) gate.Posture { return gate.PostureBalanced },
		Rule: func(_ context.Context, _ hitl.ActionScope, proposed string) (settings.ApprovalRule, bool) {
			if proposed == pathgrant.Canonical(denyRoot) {
				return denyWriteRule, true
			}
			return settings.ApprovalRule{}, false
		},
	}

	wRes, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess-rule", ProposedWriteRoot: denyRoot, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize rule-denied write root", err)
	if wRes.Authorized || wRes.Raised || !wRes.Denied || wRes.DenialCause != isolation.PathDenialApprovalRule || len(wRes.DeniedRules) != 1 {
		t.Fatalf("write-root rule denial = %+v", wRes)
	}
	if wRes.DeniedRules[0].UnitID != denyWriteRule.Source.UnitID || wRes.DeniedRules[0].PackID != denyWriteRule.Source.PackID {
		t.Fatalf("write-root DeniedRules lost source metadata: %+v", wRes.DeniedRules)
	}

	pemDir := t.TempDir()
	pemPath := filepath.Join(pemDir, "cert.pem")
	rRes, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess-rule", ProposedReadPath: pemPath, ReadDenyPaths: []string{pemDir}, ToolName: "command",
	})
	testutil.FailErr(t, "AuthorizeRead rule-denied path", err)
	if rRes.Authorized || rRes.Raised || !rRes.Denied || rRes.DenialCause != isolation.PathDenialApprovalRule || len(rRes.DeniedRules) == 0 {
		t.Fatalf("read-path rule denial = %+v", rRes)
	}
	if rRes.DeniedRules[0].UnitID != readRule.Source.UnitID || rRes.DeniedRules[0].Pattern != "*.pem" {
		t.Fatalf("read-path DeniedRules lost source metadata: %+v", rRes.DeniedRules)
	}
}

func assertBrokerControlPlaneDenialAttribution(t *testing.T) {
	cfg := fspath.CanonicalPath(t.TempDir())
	t.Setenv("LYCAON_CONFIG_DIR", cfg)

	broker := &WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
	}

	for _, root := range []string{cfg, filepath.Join(cfg, "not-yet-created", "child")} {
		wRes, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "sess-cp", ProposedWriteRoot: root, ToolName: "command",
		})
		testutil.FailErr(t, "Authorize control-plane write", err)
		if wRes.Authorized || wRes.Raised || !wRes.Denied || wRes.DenialCause != isolation.PathDenialControlPlanePolicy {
			t.Fatalf("root %s write control-plane result = %+v", root, wRes)
		}
	}

	rRes, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess-cp", ProposedReadPath: filepath.Join(cfg, "approvals.yaml"), ToolName: "command",
	})
	testutil.FailErr(t, "AuthorizeRead control-plane read", err)
	if rRes.Authorized || rRes.Raised || !rRes.Denied || rRes.DenialCause != isolation.PathDenialControlPlanePolicy {
		t.Fatalf("read control-plane result = %+v", rRes)
	}
}

func assertBrokerHumanAndExpiredAttribution(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "isolated-cfg"))
	outside := filepath.Join(t.TempDir(), "external-target")
	protectedReadDir := t.TempDir()
	protectedRead := filepath.Join(protectedReadDir, "secret.json")

	broker := &WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
		Posture:     func(string) gate.Posture { return gate.PostureBalanced },
	}

	broker.Checkpoints = &attributionCheckpoints{
		status:     api.CheckpointStatusRejected,
		resolvedBy: authzledger.ResolvedByHuman,
		reason:     "Use the attached workspace instead.",
	}
	wDeclined, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess-human", ToolCallID: "tc-1", ProposedWriteRoot: outside, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize user decline", err)
	if !wDeclined.Raised || wDeclined.Authorized || !wDeclined.Denied ||
		wDeclined.DenialCause != isolation.PathDenialUserDeclined ||
		wDeclined.UserGuidance != "Use the attached workspace instead." {
		t.Fatalf("user-declined write root = %+v", wDeclined)
	}

	rDeclined, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess-human", ToolCallID: "tc-2", ProposedReadPath: protectedRead,
		ReadDenyPaths: []string{protectedReadDir}, ToolName: "command",
	})
	testutil.FailErr(t, "AuthorizeRead user decline", err)
	if !rDeclined.Raised || rDeclined.Authorized || !rDeclined.Denied ||
		rDeclined.DenialCause != isolation.PathDenialUserDeclined ||
		rDeclined.UserGuidance != "Use the attached workspace instead." {
		t.Fatalf("user-declined read path = %+v", rDeclined)
	}

	for _, actor := range []string{"", authzledger.ResolvedBySystemDeny} {
		broker.Checkpoints = &attributionCheckpoints{
			status:     api.CheckpointStatusRejected,
			resolvedBy: actor,
			reason:     "system note must not masquerade as user guidance",
		}
		wNonHuman, wErr := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "sess-nh-" + actor, ToolCallID: "tc-nh-w", ProposedWriteRoot: outside, ToolName: "command",
		})
		testutil.FailErr(t, "Authorize nonhuman reject", wErr)
		if !wNonHuman.Raised || wNonHuman.Authorized || !wNonHuman.Denied ||
			wNonHuman.DenialCause != isolation.PathDenialNonHumanRejected || wNonHuman.UserGuidance != "" {
			t.Fatalf("actor=%q write-root nonhuman reject = %+v", actor, wNonHuman)
		}
		rNonHuman, rErr := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
			SessionID: "sess-nh-" + actor, ToolCallID: "tc-nh-r", ProposedReadPath: protectedRead,
			ReadDenyPaths: []string{protectedReadDir}, ToolName: "command",
		})
		testutil.FailErr(t, "AuthorizeRead nonhuman reject", rErr)
		if !rNonHuman.Raised || rNonHuman.Authorized || !rNonHuman.Denied ||
			rNonHuman.DenialCause != isolation.PathDenialNonHumanRejected || rNonHuman.UserGuidance != "" {
			t.Fatalf("actor=%q read-path nonhuman reject = %+v", actor, rNonHuman)
		}
	}

	cpPrior := &attributionCheckpoints{suppressed: true}
	broker.Checkpoints = cpPrior
	wPrior, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess-prior", ToolCallID: "tc-3", ProposedWriteRoot: outside, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize suppressed repeat", err)
	if cpPrior.requested != 0 || !wPrior.Raised || !wPrior.Denied || wPrior.DenialCause != isolation.PathDenialPriorUserDeclined {
		t.Fatalf("prior-declined write root = %+v (cards=%d)", wPrior, cpPrior.requested)
	}

	rPrior, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess-prior", ToolCallID: "tc-4", ProposedReadPath: protectedRead,
		ReadDenyPaths: []string{protectedReadDir}, ToolName: "command",
	})
	testutil.FailErr(t, "AuthorizeRead suppressed repeat", err)
	if cpPrior.requested != 0 || !rPrior.Raised || !rPrior.Denied || rPrior.DenialCause != isolation.PathDenialPriorUserDeclined {
		t.Fatalf("prior-declined read path = %+v (cards=%d)", rPrior, cpPrior.requested)
	}

	broker.Checkpoints = &attributionCheckpoints{status: api.CheckpointStatusExpired}
	wExpired, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess-expired", ToolCallID: "tc-5", ProposedWriteRoot: outside, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize expired checkpoint", err)
	if wExpired.Authorized || wExpired.Denied || wExpired.DenialCause != isolation.PathDenialNone {
		t.Fatalf("expired write root = %+v", wExpired)
	}

	rExpired, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess-expired", ToolCallID: "tc-6", ProposedReadPath: protectedRead,
		ReadDenyPaths: []string{protectedReadDir}, ToolName: "command",
	})
	testutil.FailErr(t, "AuthorizeRead expired checkpoint", err)
	if rExpired.Authorized || rExpired.Denied || rExpired.DenialCause != isolation.PathDenialNone {
		t.Fatalf("expired read path = %+v", rExpired)
	}
}

func TestControlPlaneReadReviewInstallsOnlyTheCurrentCall(t *testing.T) {
	state := fspath.CanonicalPath(t.TempDir())
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	target := filepath.Join(state, "authority")
	testutil.FailErr(t, "seed state", os.WriteFile(target, []byte("fixture"), 0o600))
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Store:             testutil.StandaloneChats{},
		Checkpoints:       unusedWriteRootCheckpoints{t: t},
		ReadRuntime:       runtime,
		ApprovalsDisabled: func(string) bool { return true },
	}
	in := command.SandboxReadPathAsk{
		SessionID: "session", ToolCallID: "first-call", ToolName: "command",
		Command: "cat", ProposedReadPath: target,
	}
	reviews := 0
	review := func(_ context.Context, request sandboxAskRequest) (sandboxAskResolution, error) {
		reviews++
		card, err := request.BuildCard()
		testutil.FailErr(t, "build read checkpoint", err)
		if len(card.Plan.Options) != 1 || card.Plan.Options[0].Rung != hitl.ApprovalRungOnce {
			t.Fatalf("unexpected approved scope: %+v", card.Plan.Options)
		}
		option := card.Plan.Options[0]
		if len(option.Authority) != 1 || option.Authority[0].Kind != hitl.AuthorityGrant ||
			option.Authority[0].Grant == nil || option.Authority[0].Grant.Predicate.ControlPlane == nil || option.Authority[0].Grant.Permit == nil {
			t.Fatalf("unexpected authority: %+v", option.Authority)
		}
		delta := option.Authority[0]
		binding := delta.Grant.Predicate.ControlPlane.Binding
		if binding.Path != pathgrant.Canonical(target) || binding.Access != confine.AccessRead || binding.Subject != confine.ControlPlaneStateTree {
			t.Fatalf("unexpected binding: %+v", binding)
		}
		if reviews == 2 {
			return sandboxAskResolution{Answered: true, Raised: true, Denied: true, HumanDeclined: true}, nil
		}
		identity := confine.ControlPlaneInvocation{
			SessionID: delta.Grant.Permit.Identity.SessionID, ToolCallID: delta.Grant.Permit.Identity.ToolCallID,
		}
		created, err := runtime.InstallControlPlaneAccess(identity, binding, delta.Grant.Permit.ActionDigest, "checkpoint")
		testutil.FailErr(t, "install reviewed read", err)
		if !created {
			t.Fatal("first checkpoint did not issue a permit")
		}
		return sandboxAskResolution{Answered: true, Raised: true, Authorized: true}, nil
	}
	first, err := broker.authorizeReadPath(t.Context(), in, review)
	testutil.FailErr(t, "review first call", err)
	if !first.Authorized || first.ControlPlanePermit == nil {
		t.Fatalf("review did not authorize the exact read: %+v", first)
	}
	again, err := broker.authorizeReadPath(t.Context(), in, review)
	testutil.FailErr(t, "resume first call", err)
	if again.ControlPlanePermit != first.ControlPlanePermit || reviews != 1 {
		t.Fatal("resuming the same call minted another permit")
	}
	in.ToolCallID = "second-call"
	second, err := broker.authorizeReadPath(t.Context(), in, review)
	testutil.FailErr(t, "review second call", err)
	if !second.Denied || second.Authorized || second.ControlPlanePermit != nil || reviews != 2 {
		t.Fatalf("the previous review covered another call: %+v", second)
	}
	if roots := runtime.SessionWriteRoots(in.SessionID, ""); len(roots) != 0 {
		t.Fatalf("one-use review installed reusable access: %v", roots)
	}
}

func TestBuildControlPlaneCardTargetKindsAndUnknownAccessRefusal(t *testing.T) {
	t.Parallel()

	dir := fspath.CanonicalPath(t.TempDir())
	path := filepath.Join(dir, "config.yaml")
	in := controlPlaneReviewInput{
		tool:       "command",
		projectDir: dir,
		chatID:     "sess-1",
		command:    "cat config.yaml",
		identity: confine.ControlPlaneInvocation{
			SessionID:  "sess-1",
			ToolCallID: "call-1",
			ProjectID:  "proj-1",
		},
	}

	for _, tc := range []struct {
		name     string
		access   confine.FilesystemAccess
		wantKind api.ApprovalTargetKind
	}{
		{name: "read", access: confine.AccessRead, wantKind: api.ApprovalTargetKindControlPlaneRead},
		{name: "write", access: confine.AccessWrite, wantKind: api.ApprovalTargetKindControlPlaneWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			binding := confine.ControlPlaneAccessBinding{
				Subject:        confine.ControlPlaneStateTree,
				Path:           path,
				ResolvedPath:   path,
				Access:         tc.access,
				ParentIdentity: "parent-1",
				EntryIdentity:  "entry-1",
			}
			act := controlPlaneAction(in, binding)
			card, err := buildControlPlaneCard(in, act, binding, hitl.GrantKey(act).String())
			if err != nil {
				t.Fatalf("buildControlPlaneCard(%q) unexpected error: %v", tc.access, err)
			}
			if len(card.Plan.Subject.Targets) != 1 || card.Plan.Subject.Targets[0].Kind != tc.wantKind {
				t.Fatalf("targets = %+v, want single target with kind %q", card.Plan.Subject.Targets, tc.wantKind)
			}
		})
	}

	for _, invalid := range []confine.FilesystemAccess{"", confine.FilesystemAccess("execute")} {
		t.Run("invalid_"+string(invalid), func(t *testing.T) {
			t.Parallel()
			if kind, ok := hitl.ApprovalTargetKindControlPlane(invalid); ok || kind != "" {
				t.Fatalf("ApprovalTargetKindControlPlane(%q) = (%q, %v), want (\"\", false)", invalid, kind, ok)
			}
			binding := confine.ControlPlaneAccessBinding{
				Subject:        confine.ControlPlaneStateTree,
				Path:           path,
				ResolvedPath:   path,
				Access:         invalid,
				ParentIdentity: "parent-1",
				EntryIdentity:  "entry-1",
			}
			act := controlPlaneAction(in, binding)
			_, err := buildControlPlaneCard(in, act, binding, hitl.GrantKey(act).String())
			rej := toolrejection.AsToolReject(err)
			if rej == nil || rej.Code != policycode.HostApprovalPlanInvalid {
				t.Fatalf("buildControlPlaneCard(%q) err = %v, want ToolReject %q", invalid, err, policycode.HostApprovalPlanInvalid)
			}
		})
	}
}
