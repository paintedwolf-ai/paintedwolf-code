package hitl_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordedUnlocks struct{ unlocks []presence.Unlock }

func (r *recordedUnlocks) RecordUnlockTx(_ context.Context, _ *sql.Tx, _ string, unlock presence.Unlock) error {
	r.unlocks = append(r.unlocks, unlock)
	return nil
}

type heldFixture struct {
	mgr       *hitl.Checkpoints
	ctx       context.Context
	sessionID string
	key       ed25519.PrivateKey
	unlocks   *presence.Unlocks
	recorded  *recordedUnlocks
}

func newHeldFixture(t *testing.T) heldFixture {
	t.Helper()
	sqlDB, mgr, sessionID := newTestManager(t)
	insertSession(t, sqlDB, sessionID)
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "generate presence key", err)
	broker := presence.NewBroker()
	testutil.FailErr(t, "configure presence key", broker.Configure(base64.RawURLEncoding.EncodeToString(publicKey)))
	unlocks, recorded := presence.NewUnlocks(broker), &recordedUnlocks{}
	mgr.Presence.SetVaultUnlock(broker, unlocks, recorded)
	mgr.Authority.SetApprovalAuthorityInstaller(noopApprovalInstaller{})
	return heldFixture{
		mgr: mgr, ctx: testdbseed.OwnerCaller(t, context.Background(), sqlDB), sessionID: sessionID,
		key: privateKey, unlocks: unlocks, recorded: recorded,
	}
}

var heldRecipients = []secretmatch.Recipient{{
	ID: "https://api.example.com:443", Label: "https://api.example.com", Surface: secretmatch.SurfaceHTTPRequest,
	Kind: secretmatch.DestinationService,
}}

func (f heldFixture) held() *hitl.HeldRelease {
	return &hitl.HeldRelease{
		ProjectID: testdbseed.DefaultProjectID, ChatSessionID: f.sessionID,
		Secrets:    []hitl.HeldSecret{{SecretID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Version: 1, Name: "Deploy key"}},
		Recipients: heldRecipients,
	}
}

// requestHeld raises a card that would hand a person's value to a service.
func (f heldFixture) requestHeld(t *testing.T) string {
	t.Helper()
	resp, err := requestSecretApprovalCheckpoint(t, f.ctx, f.mgr, hitl.CheckpointRequest{
		SessionID: f.sessionID, Kind: api.CheckpointKindToolApproval,
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "http_request",
			},
			Scope: hitl.ActionScope{
				SessionID: f.sessionID,
			},
		},
		Payload: &hitl.SecretScreen{
			Surface: string(heldRecipients[0].Surface), SurfaceLabel: heldRecipients[0].Surface.Label(),
			DestinationKind: heldRecipients[0].Kind, CanRedact: heldRecipients[0].Surface.CanRedact(), Managed: true,
			DestinationID: heldRecipients[0].ID, DestinationLabel: heldRecipients[0].Label, Recipients: heldRecipients,
			RuleID: secretmatch.ManagedRuleID, RuleTitle: secretmatch.ManagedRuleTitle, GenericShape: "Protected value",
			Occurrences: 1, SourceKind: "tool_argument", OriginKind: "field", Held: f.held(),
		},
	})
	testutil.FailErr(t, "request held send", err)
	return resp.CheckpointID
}

// requestUnlock raises the card that only unlocks the chat.
func (f heldFixture) requestUnlock(t *testing.T) string {
	t.Helper()
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "http_request",
		},
		Scope: hitl.ActionScope{
			SessionID: f.sessionID,
		},
	}
	plan, err := hitl.NewUnlockPlan(action, *f.held(), &hitl.SecretScreen{
		Surface: string(heldRecipients[0].Surface), SurfaceLabel: heldRecipients[0].Surface.Label(),
		DestinationKind: heldRecipients[0].Kind, CanRedact: heldRecipients[0].Surface.CanRedact(), Managed: true,
		DestinationID: heldRecipients[0].ID, DestinationLabel: heldRecipients[0].Label, Recipients: heldRecipients,
	})
	testutil.FailErr(t, "build unlock plan", err)
	resp, err := f.mgr.RequestCheckpoint(f.ctx, hitl.CheckpointRequest{
		SessionID: f.sessionID, Kind: api.CheckpointKindToolApproval, Title: hitl.TitleUnlockForThisChat,
		ProposedAction: &action, ApprovalPlan: plan,
	})
	testutil.FailErr(t, "request unlock", err)
	return resp.CheckpointID
}

func (f heldFixture) proof(t *testing.T, challenge hitl.UnlockChallenge) presence.Proof {
	t.Helper()
	signature := ed25519.Sign(f.key, presence.SigningMessage(challenge.ProofPayload, string(api.PresenceAuthenticatorMacOS)))
	return presence.Proof{
		ChallengeID: challenge.ID, Authenticator: string(api.PresenceAuthenticatorMacOS),
		Signature: base64.RawURLEncoding.EncodeToString(signature),
	}
}

// approveWithPresence answers option the way the desktop shell does.
func (f heldFixture) approveWithPresence(t *testing.T, checkpointID, optionID string) (*hitl.CheckpointResponse, hitl.UnlockChallenge) {
	t.Helper()
	challenge, err := f.mgr.Presence.BeginUnlockChallenge(f.ctx, f.sessionID, checkpointID, optionID, "main")
	testutil.FailErr(t, "begin unlock challenge", err)
	final, err := f.mgr.Authority.ResolveApprovalOptionBy(f.ctx, f.sessionID, checkpointID, optionID, hitl.AttestedApproval(f.proof(t, challenge)))
	testutil.FailErr(t, "approve with presence", err)
	return final, challenge
}

func TestHeldPlanOffersNoChoiceThatAnswersWithoutThePerson(t *testing.T) {
	f := newHeldFixture(t)
	f.requestHeld(t)
	pending, err := f.mgr.ListPending(f.ctx, f.sessionID, nil)
	testutil.FailErr(t, "list pending", err)
	plan := pending[0].ToolApproval.Plan
	if plan.HeldRelease == nil || plan.HeldRelease.Secrets[0].Name != "Deploy key" || len(plan.HeldRelease.Recipients) != 1 {
		t.Fatalf("held release = %+v", plan.HeldRelease)
	}
	for _, option := range plan.Options {
		if option.Kind == api.ApprovalOptionKindQuiet {
			t.Fatalf("a held send offers quiet option %s", option.ID)
		}
	}
}

func TestLockedChatRefusesAnApprovalWithoutPresence(t *testing.T) {
	f := newHeldFixture(t)
	checkpointID := f.requestHeld(t)
	if _, err := f.mgr.Authority.ResolveApprovalOption(f.ctx, f.sessionID, checkpointID, "send_unchanged"); !errors.Is(err, hitl.ErrPresenceRequired) {
		t.Fatalf("bearer-only approval error = %v", err)
	}
	if len(f.recorded.unlocks) != 0 {
		t.Fatal("a refused approval recorded an unlock")
	}
}

// Presence on a locked chat's approval unlocks the chat once the approval
// commits, and the audit row lands in that commit.
func TestPresenceOnAnApprovalUnlocksTheChat(t *testing.T) {
	f := newHeldFixture(t)
	final, challenge := f.approveWithPresence(t, f.requestHeld(t), "send_unchanged")
	if final.Status != api.CheckpointStatusApproved {
		t.Fatalf("final = %+v", final)
	}
	if len(f.recorded.unlocks) != 1 || f.recorded.unlocks[0].ID != challenge.ID {
		t.Fatalf("recorded unlocks = %+v", f.recorded.unlocks)
	}
	if unlock, open := f.unlocks.Active(f.sessionID); !open || unlock.ID != challenge.ID {
		t.Fatalf("chat unlock = %+v, %v", unlock, open)
	}
}

// While the chat is unlocked, a new recipient's card is an ordinary choice.
func TestUnlockedChatApprovesWithoutPresence(t *testing.T) {
	f := newHeldFixture(t)
	f.approveWithPresence(t, f.requestHeld(t), "send_unchanged")
	next := f.requestHeld(t)
	if _, err := f.mgr.Presence.BeginUnlockChallenge(f.ctx, f.sessionID, next, "send_unchanged", "main"); !errors.Is(err, hitl.ErrPresenceNotRequired) {
		t.Fatalf("unlocked challenge error = %v", err)
	}
	final, err := f.mgr.Authority.ResolveApprovalOption(f.ctx, f.sessionID, next, "send_unchanged")
	testutil.FailErr(t, "unlocked approval", err)
	if final.Status != api.CheckpointStatusApproved || len(f.recorded.unlocks) != 1 {
		t.Fatalf("final = %+v, unlocks = %d", final, len(f.recorded.unlocks))
	}
}

// The unlock card's one choice needs presence and opens the chat.
func TestUnlockCardOpensTheChat(t *testing.T) {
	f := newHeldFixture(t)
	checkpointID := f.requestUnlock(t)
	if _, err := f.mgr.Authority.ResolveApprovalOption(f.ctx, f.sessionID, checkpointID, "unlock_for_chat"); !errors.Is(err, hitl.ErrPresenceRequired) {
		t.Fatalf("bearer-only unlock error = %v", err)
	}
	f.approveWithPresence(t, checkpointID, "unlock_for_chat")
	if _, open := f.unlocks.Active(f.sessionID); !open {
		t.Fatal("the unlock card left the chat locked")
	}
}

// A proof answers the exact card and option it was issued for.
func TestUnlockProofCannotAnswerAnotherCard(t *testing.T) {
	f := newHeldFixture(t)
	first := f.requestHeld(t)
	challenge, err := f.mgr.Presence.BeginUnlockChallenge(f.ctx, f.sessionID, first, "send_unchanged", "main")
	testutil.FailErr(t, "begin unlock challenge", err)
	second := f.requestHeld(t)
	if second == first {
		t.Fatal("two requests shared one card")
	}
	if _, err := f.mgr.Authority.ResolveApprovalOptionBy(f.ctx, f.sessionID, second, "send_unchanged", hitl.AttestedApproval(f.proof(t, challenge))); !errors.Is(err, presence.ErrDenied) {
		t.Fatalf("cross-card proof error = %v", err)
	}
	if _, open := f.unlocks.Active(f.sessionID); open {
		t.Fatal("a refused proof unlocked the chat")
	}
}

// A redacted send strips the value, so it sends nothing held and needs no presence.
func TestRedactedSendNeedsNoPresence(t *testing.T) {
	f := newHeldFixture(t)
	checkpointID := f.requestHeld(t)
	if _, err := f.mgr.Presence.BeginUnlockChallenge(f.ctx, f.sessionID, checkpointID, "send_redacted", "main"); !errors.Is(err, hitl.ErrPresenceNotRequired) {
		t.Fatalf("redacted challenge error = %v", err)
	}
	final, err := f.mgr.Authority.ResolveApprovalOption(f.ctx, f.sessionID, checkpointID, "send_redacted")
	testutil.FailErr(t, "redacted send", err)
	if !final.Result.RedactSecrets {
		t.Fatalf("redacted final = %+v", final.Result)
	}
	if _, open := f.unlocks.Active(f.sessionID); open {
		t.Fatal("a redacted send unlocked the chat")
	}
}

// Confirming one card unlocks the chat and answers its open unlock-only
// card in the same moment, so the person never confirms the same thing twice.
func TestPresenceAnswersTheChatsOpenUnlockCard(t *testing.T) {
	f := newHeldFixture(t)
	unlockCard := f.requestUnlock(t)
	f.approveWithPresence(t, f.requestHeld(t), "send_unchanged")
	settled, err := f.mgr.PollCheckpoint(f.ctx, unlockCard)
	testutil.FailErr(t, "poll unlock card", err)
	if !hitl.CheckpointAuthorizes(settled) || settled.Result.OptionID != "unlock_for_chat" {
		t.Fatalf("unlock card = %+v", settled)
	}
}

// A card that also approves a recipient keeps its own question.
func TestUnlockingLeavesOtherRecipientsCardsOpen(t *testing.T) {
	f := newHeldFixture(t)
	other := f.requestHeld(t)
	f.approveWithPresence(t, f.requestUnlock(t), "unlock_for_chat")
	pending, err := f.mgr.PollCheckpoint(f.ctx, other)
	testutil.FailErr(t, "poll recipient card", err)
	if pending.Status != api.CheckpointStatusPending {
		t.Fatalf("recipient card = %+v", pending)
	}
}

func requestCombinedPathAndHeldCheckpoint(t *testing.T, f *heldFixture) (string, string) {
	t.Helper()
	outsidePath := pathgrant.Canonical(filepath.Join(t.TempDir(), "outside", "config.yaml"))
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:     "http_request",
			Args:     map[string]any{"path": outsidePath},
			ActionID: "call-combined",
		},
		Scope: hitl.ActionScope{
			SessionID: f.sessionID,
			ProjectID: testdbseed.DefaultProjectID,
		},
	}

	pathGrant := hitl.ApprovalGrant{
		ID: "grant_read_outside", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: f.sessionID, ProjectID: testdbseed.DefaultProjectID,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  outsidePath,
			Path:     &pathgrant.Path{Path: outsidePath, Access: pathgrant.AccessRead, Tree: false},
		},
		Title: hitl.TitleAllowForThisChat, Coverage: outsidePath, GrantedAt: time.Now().UTC(),
		ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "a different path is requested",
	}
	pathDecision := &gate.Decision{
		Primary: api.GateCapabilityWidening, Posture: gate.PostureBalanced,
		Cited: []gate.Fact{{Gate: api.GateCapabilityWidening, Key: "path", Value: outsidePath, Source: "host"}},
	}
	pathPrimary, pathCited, pathReasons := hitl.PresentDecision(pathDecision)
	pathPlan, err := hitl.NewApprovalPlanWithPathSubjects(
		action,
		hitl.ApprovalStagePreSpawn,
		hitl.ApprovalSubject{
			Kind:    hitl.ApprovalSubjectPathAccess,
			Title:   "Allow path access",
			Targets: []hitl.ApprovalTarget{{Kind: api.ApprovalTargetKindReadPath, Label: outsidePath}},
		},
		hitl.ApprovalPresentation{Action: "Access path", Impact: outsidePath, Gate: pathPrimary, Cited: pathCited},
		pathReasons,
		[]hitl.ApprovalOption{hitl.GrantOption(hitl.ApprovalGrantOffer{
			ID: pathGrant.ID, Rung: hitl.ApprovalRungChat, Scope: pathGrant.Scope, Title: pathGrant.Title,
			Coverage: pathGrant.Coverage, ExpiresWhen: pathGrant.ExpiresWhen, ReaskWhen: pathGrant.ReaskWhen,
			Grant: pathGrant, Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &pathGrant}},
		})},
		[]hitl.ApprovalPathSubject{{Path: outsidePath, Access: pathgrant.AccessRead}},
		hitl.FaceContext{},
	)
	testutil.FailErr(t, "build path plan", err)

	fingerprints := []secretmatch.SecretFingerprint{"fp-deploy-key"}
	secretGrant := hitl.ApprovalGrant{
		ID: "grant_secret_chat", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: f.sessionID, ProjectID: testdbseed.DefaultProjectID,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategorySecret,
			Pattern:  secretmatch.FingerprintDigest(fingerprints),
		},
		Witness:            hitl.SecretReleaseWitness(heldRecipients),
		SecretRecipients:   heldRecipients,
		SecretFingerprints: []string{"fp-deploy-key"},
		Title:              hitl.TitleAllowForThisChat, Coverage: "protected value for this chat", GrantedAt: time.Now().UTC(),
		ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "a secret value or recipient changes",
	}
	baseToolGrant := hitl.ApprovalGrant{
		ID: "grant_tool_chat", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: f.sessionID, ProjectID: testdbseed.DefaultProjectID,
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryTool, Pattern: "http_request"},
		Title:     hitl.TitleAllowForThisChat, Coverage: "http_request", GrantedAt: time.Now().UTC(),
		ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "a different tool is requested",
	}
	toolPlan, err := hitl.NewApprovalPlan(
		action,
		hitl.ApprovalStagePreSpawn,
		hitl.ApprovalSubject{
			Kind:    hitl.ApprovalSubjectAction,
			Title:   "Allow tool action",
			Targets: []hitl.ApprovalTarget{{Kind: api.ApprovalTargetKindTool, Label: "http_request"}},
		},
		hitl.ApprovalPresentation{Action: "Run http_request", Impact: "http_request", Gate: pathPrimary, Cited: pathCited},
		pathReasons,
		[]hitl.ApprovalOption{hitl.GrantOption(hitl.ApprovalGrantOffer{
			ID: baseToolGrant.ID, Rung: hitl.ApprovalRungChat, Scope: baseToolGrant.Scope, Title: baseToolGrant.Title,
			Coverage: baseToolGrant.Coverage, ExpiresWhen: baseToolGrant.ExpiresWhen, ReaskWhen: baseToolGrant.ReaskWhen,
			Grant: baseToolGrant, Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &baseToolGrant}},
		})},
		hitl.FaceContext{},
	)
	testutil.FailErr(t, "build tool plan", err)

	secretPlan, err := hitl.ComposeSecretPermission(toolPlan, action, &hitl.SecretPermission{
		Screen: hitl.SecretScreen{
			Surface: string(heldRecipients[0].Surface), SurfaceLabel: heldRecipients[0].Surface.Label(),
			DestinationKind: heldRecipients[0].Kind, CanRedact: heldRecipients[0].Surface.CanRedact(), Managed: true,
			DestinationID: heldRecipients[0].ID, DestinationLabel: heldRecipients[0].Label, Recipients: heldRecipients,
			Held: f.held(),
		},
		Offers: []hitl.ApprovalGrantOffer{{
			ID: secretGrant.ID, Rung: hitl.ApprovalRungChat, Scope: secretGrant.Scope, Title: secretGrant.Title,
			Coverage: secretGrant.Coverage, ExpiresWhen: secretGrant.ExpiresWhen, ReaskWhen: secretGrant.ReaskWhen,
			Grant: secretGrant, Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &secretGrant}},
		}},
		Fingerprints: fingerprints,
	}, hitl.FaceContext{})
	testutil.FailErr(t, "compose secret permission onto network plan", err)

	combined, _, err := hitl.ComposeCapabilityApprovals(action, []*hitl.PreparedApproval{
		{Request: hitl.CheckpointRequest{
			ProjectID: testdbseed.DefaultProjectID, SessionID: f.sessionID,
			Kind: api.CheckpointKindToolApproval, ProposedAction: &action,
			ApprovalPlan: pathPlan, Decision: pathDecision,
		}},
		{Request: hitl.CheckpointRequest{
			ProjectID: testdbseed.DefaultProjectID, SessionID: f.sessionID,
			Kind: api.CheckpointKindToolApproval, ProposedAction: &action,
			ApprovalPlan: secretPlan, Decision: pathDecision,
		}},
	})
	testutil.FailErr(t, "compose combined approval plan", err)
	if len(combined.PathSubjects) != 1 || combined.Held == nil {
		t.Fatalf("combined plan missing path subjects or held release: %+v", combined)
	}

	resp, err := f.mgr.RequestCheckpoint(f.ctx, hitl.CheckpointRequest{
		SessionID: f.sessionID, Kind: api.CheckpointKindToolApproval, Title: "Combined approval",
		ProposedAction: &action, ApprovalPlan: combined,
	})
	testutil.FailErr(t, "request combined checkpoint", err)

	var approveOptionID string
	for _, opt := range combined.Options {
		if opt.DecisionAction == hitl.ApprovalOptionApprove {
			approveOptionID = opt.ID
			break
		}
	}
	if approveOptionID == "" {
		t.Fatalf("combined plan has no approving option: %+v", combined.Options)
	}
	return resp.CheckpointID, approveOptionID
}

func TestCombinedPathAndHeldReleaseRequiresPathRungsWithPresence(t *testing.T) {
	f := newHeldFixture(t)
	checkpointID, approveOptionID := requestCombinedPathAndHeldCheckpoint(t, &f)

	// Missing path_rungs fails closed even with a valid presence proof, leaving
	// the checkpoint pending and the chat locked before retry.
	challenge, err := f.mgr.Presence.BeginUnlockChallenge(f.ctx, f.sessionID, checkpointID, approveOptionID, "main")
	testutil.FailErr(t, "begin unlock challenge", err)
	if _, err := f.mgr.Authority.ResolveApprovalOptionBy(
		f.ctx, f.sessionID, checkpointID, approveOptionID,
		hitl.AttestedApproval(f.proof(t, challenge)),
	); err == nil {
		t.Fatal("expected resolution without path_rungs to fail closed")
	}
	pending, err := f.mgr.PollCheckpoint(f.ctx, checkpointID)
	testutil.FailErr(t, "poll checkpoint after omitted path_rungs", err)
	if api.CheckpointStatus(pending.Status) != api.CheckpointStatusPending {
		t.Fatalf("expected checkpoint to remain pending after omitted path_rungs, got %+v", pending)
	}
	if _, open := f.unlocks.Active(f.sessionID); open {
		t.Fatal("failed omitted-rung attempt unlocked the chat")
	}

	// Supplying the chosen path rung with the same presence proof approves and unlocks the chat.
	final, err := f.mgr.Authority.ResolveApprovalOptionBy(
		f.ctx, f.sessionID, checkpointID, approveOptionID,
		hitl.AttestedApproval(f.proof(t, challenge)).WithPathRungs([]int{1}),
	)
	testutil.FailErr(t, "approve combined checkpoint with path_rungs and presence", err)
	if !hitl.CheckpointAuthorizes(final) {
		t.Fatalf("expected combined checkpoint approval, got %+v", final)
	}
	if _, open := f.unlocks.Active(f.sessionID); !open {
		t.Fatal("expected combined approval with presence to unlock chat")
	}
}
