//go:build linux || darwin

package toolexecution

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// cardReview keeps the card a call raises and answers it with the once option.
type cardReview struct {
	hitl.CheckpointManager
	store hitl.CapabilityGrantStore
	cards []hitl.CheckpointRequest
}

func (r *cardReview) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	r.cards = append(r.cards, req)
	for _, option := range req.ApprovalPlan.Options {
		if option.Rung != hitl.ApprovalRungOnce {
			continue
		}
		for _, delta := range option.Authority {
			if delta.Grant != nil {
				if _, err := r.store.ApplyGrant(*delta.Grant); err != nil {
					return nil, err
				}
			}
		}
	}
	return &hitl.CheckpointResponse{CheckpointID: "review", Status: hitl.DecisionStatusPending}, nil
}
func (*cardReview) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{Status: hitl.DecisionStatusApproved, Result: &hitl.DecisionResult{Approved: true}}, nil
}
func (*cardReview) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

// secondSubjectGate adds a second ladder to the capability card.
type secondSubjectGate struct {
	resourceSocketGate
	offered bool
}

func (g secondSubjectGate) AbsorbedGrantOffers(action hitl.ProposedAction, _ *hitl.ApprovalResult) []hitl.ApprovalGrantOffer {
	if !g.offered {
		return nil
	}
	offer := hitl.ExactActionOffer(action)
	offer.Group = hitl.GroupAlsoAllow
	return []hitl.ApprovalGrantOffer{offer}
}

type capabilityCard struct {
	sockets                                            int
	direct, serviceWrites, project, second, usesSecret bool
}

func (c capabilityCard) String() string {
	return fmt.Sprintf("sockets=%d,direct=%t,service_writes=%t,project=%t,second=%t,secret=%t",
		c.sockets, c.direct, c.serviceWrites, c.project, c.second, c.usesSecret)
}

func capabilityCards() []capabilityCard {
	bools := []bool{false, true}
	var cards []capabilityCard
	for sockets := range 3 {
		for _, direct := range bools {
			if sockets == 0 && !direct {
				continue
			}
			for _, writes := range bools {
				for _, project := range bools {
					for _, second := range bools {
						for _, secret := range bools {
							if secret && !project {
								continue // Protected values belong to a project.
							}
							cards = append(cards, capabilityCard{sockets, direct, writes, project, second, secret})
						}
					}
				}
			}
		}
	}
	return cards
}

// An approval gives what its card names, for no longer than the option says,
// whichever capabilities a call combines.
func TestCapabilityCardGivesWhatItNames(t *testing.T) {
	offered := map[hitl.ApprovalOptionRung]int{}
	for _, card := range capabilityCards() {
		t.Run(card.String(), func(t *testing.T) {
			plan := raiseCapabilityCard(t, card)
			for _, option := range plan.Options {
				if option.Disabled {
					if len(option.Authority) != 0 {
						t.Errorf("unavailable %s option holds authority: %+v", option.Rung, option.Authority)
					}
					continue
				}
				offered[option.Rung]++
				for _, delta := range option.Authority {
					if reason := unnamedAuthority(plan, option, delta); reason != "" {
						t.Errorf("%s option (%s) %s", option.Rung, option.Coverage, reason)
					}
				}
			}
		})
	}
	for _, rung := range []hitl.ApprovalOptionRung{hitl.ApprovalRungOnce, hitl.ApprovalRungDay, hitl.ApprovalRungChat, hitl.ApprovalRungProject} {
		if offered[rung] == 0 {
			t.Errorf("no card offered the %s duration", rung)
		}
	}
}

func raiseCapabilityCard(t *testing.T, card capabilityCard) *hitl.ApprovalPlan {
	t.Helper()
	ctx := socketInvocationContext(t)
	root := shortTempDir(t)
	store := settings.NewMemoryCapabilityGrantStore()
	sockets := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(sockets.Close)
	executor := NewExecutor(nil, nil, "")
	executor.Capabilities.SetSocketCapabilityRuntime(sockets)
	executor.Capabilities.SetDirectIPCapabilityRuntime(approvalstate.NewDirectIPCapabilityRuntime(store))
	review := &cardReview{store: store}
	executor.Approvals.SetCheckpointManager(ctx, review, secondSubjectGate{offered: card.second})

	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract is unavailable")
	}
	tc := httpRequestSocketContext(t, root)
	tc.Invocation.Contract = contract
	if !card.project {
		tc.Identity.ProjectID = ""
	}
	if card.serviceWrites {
		tc.Host.RealizationWriteRoots = []string{filepath.Join(root, "service-state")}
	}
	request := map[string]any{}
	if card.sockets > 0 {
		var paths []any
		for i := range card.sockets {
			path := filepath.Join(root, fmt.Sprintf("s%d", i))
			_ = listenUnixSocket(t, path)
			paths = append(paths, path)
		}
		request["socket_paths"] = paths
	}
	if card.direct {
		request["direct_ip"] = map[string]any{"declared_destinations": []any{"udp://time.example.test:123"}}
	}
	args := map[string]any{"command": "external -- fixture-client", "capability_request": request}
	var err error
	if card.sockets > 0 {
		_, err = executor.Capabilities.preflightSocketCapability(ctx, "command", args, tc)
	} else {
		_, err = executor.Capabilities.preflightDirectIPCapability(ctx, "command", args, tc, false)
	}
	testutil.FailErr(t, "raise the capability card", err)
	if len(review.cards) != 1 {
		t.Fatalf("raised %d cards, want one", len(review.cards))
	}
	plan := review.cards[0].ApprovalPlan
	if !card.usesSecret {
		return plan
	}
	action := *review.cards[0].ProposedAction
	plan, err = hitl.ComposeSecretPermission(plan, action, cardSecretPermission(action), hitl.FaceContext{})
	testutil.FailErr(t, "add the protected value to the card", err)
	return plan
}

func cardSecretPermission(action hitl.ProposedAction) *hitl.SecretPermission {
	recipient := secretmatch.Recipient{ID: "origin", Label: "http://localhost:8080", Surface: secretmatch.SurfaceHTTPRequest, Kind: secretmatch.DestinationService}
	value := secretmatch.SecretFingerprint("value")
	grant := hitl.ApprovalGrant{
		ID: "secret-chat", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: action.Scope.ChatSession(), ProjectID: action.Scope.ProjectID,
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySecret, Pattern: secretmatch.FingerprintDigest([]secretmatch.SecretFingerprint{value})},
		SecretRecipients: []secretmatch.Recipient{recipient}, SecretFingerprints: []string{string(value)},
		Witness: hitl.SecretReleaseWitness([]secretmatch.Recipient{recipient}), Coverage: "Service password with the service",
	}
	chat := hitl.ApprovalGrantOffer{ID: grant.ID, Rung: hitl.ApprovalRungChat, Scope: grant.Scope, Grant: grant, Coverage: grant.Coverage}
	return &hitl.SecretPermission{
		ConnectPorts: []uint16{8080}, Fingerprints: []secretmatch.SecretFingerprint{value},
		Screen: hitl.SecretScreen{
			Surface: string(recipient.Surface), Managed: true, SecretNames: []string{"Service password"}, Recipients: []secretmatch.Recipient{recipient},
			DestinationID: recipient.ID, DestinationLabel: recipient.Label, DestinationKind: recipient.Kind,
			OriginKind: secretmatch.OriginField, SourcePath: "arguments",
		},
		Offers: []hitl.ApprovalGrantOffer{hitl.DayRung(chat), chat},
	}
}

// unnamedAuthority says how a grant goes beyond the option that carries it.
func unnamedAuthority(plan *hitl.ApprovalPlan, option hitl.ApprovalOption, delta hitl.ApprovalAuthorityDelta) string {
	grant := delta.Grant
	if grant == nil || grant.Scope == hitl.ApprovalGrantScopeOnce {
		return ""
	}
	widths := []hitl.ApprovalGrantScope{"", hitl.ApprovalGrantScopeChat, hitl.ApprovalGrantScopeProject, hitl.ApprovalGrantScopeDevice}
	if slices.Index(widths, grant.Scope) > slices.Index(widths, option.Scope) {
		return fmt.Sprintf("gives %s for the %s", grant.Predicate.Category, grant.Scope)
	}
	if option.Rung == hitl.ApprovalRungDay && grant.TTLSeconds == 0 && delta.TTLSeconds == 0 {
		return fmt.Sprintf("gives %s without an end", grant.Predicate.Category)
	}
	if targets := grant.SocketTargets(); len(targets) > 0 {
		for _, target := range targets {
			if !slices.ContainsFunc(plan.Subject.Targets, func(shown hitl.ApprovalTarget) bool {
				return shown.Kind == api.ApprovalTargetKindSocket && shown.Label == target.ApprovedPath
			}) {
				return "gives a socket the card does not list: " + target.ApprovedPath
			}
		}
		return ""
	}
	if port := grant.Predicate.LocalPort; port != nil {
		if !slices.ContainsFunc(plan.Subject.Targets, func(shown hitl.ApprovalTarget) bool { return shown.Label == port.TargetLabel() }) {
			return "gives a port the card does not list: " + port.TargetLabel()
		}
		return ""
	}
	if grant.Coverage == "" || !strings.Contains(option.Coverage, grant.Coverage) {
		return fmt.Sprintf("gives %s that the option does not name: %s", grant.Predicate.Category, grant.Coverage)
	}
	return ""
}

func socketPlanAction() hitl.ProposedAction {
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Presentation: hitl.ActionPresentation{
			Command: "docker version",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-docker",
			ProjectDir: "/tmp/gitea",
			ProjectID:  "proj-gitea",
		},
	}
}

func socketPlanPresentation() (hitl.ApprovalPresentation, []api.ApprovalGate) {
	_, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn, Ran: gate.ProducerApprovalRequest,
		ApprovalRequest: &gate.ApprovalRequest{Count: 1},
	}, gate.DefaultPosture)
	primary, cited, reasons := hitl.PresentDecision(decision)
	return hitl.ApprovalPresentation{
		Action: "Connect to local services", Impact: "Connect to 1 local service target(s).",
		Gate: primary, Cited: cited,
	}, reasons
}

func TestSocketProjectDayPlanContinuesHeldSubject(t *testing.T) {
	action := socketPlanAction()
	grant := confine.SocketGrant{ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock"}
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{grant})
	if len(offers) != 3 || offers[0].Rung != hitl.ApprovalRungDay || offers[0].Scope != hitl.ApprovalGrantScopeProject || offers[2].Rung != hitl.ApprovalRungProject {
		t.Fatalf("project-backed socket offers = %+v", offers)
	}
	permit := socketPermitDelta(action, "digest", tools.ToolContext{
		Identity: tools.InvocationIdentity{ToolCallID: "call-1"},
	}, []hitl.ApprovalSocketTarget{
		{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath},
	})
	options := socketCapabilityOptions(permit, offers, nil)
	presentation, reasons := socketPlanPresentation()
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectSocketSet, Title: "Allow local service: docker.sock",
		Targets: []hitl.ApprovalTarget{{Kind: "socket", Label: grant.ApprovedPath}},
	}, presentation, reasons, options, hitl.FaceContext{})
	testutil.FailErr(t, "NewApprovalPlan", err)

	var day hitl.ApprovalOption
	for _, option := range plan.Options {
		if option.Rung == hitl.ApprovalRungDay && option.Group == "" {
			day = option
		}
	}
	if day.ID == "" {
		t.Fatal("composed plan has no primary day option")
	}
	if !plan.OptionContinues(day) {
		t.Fatalf("project-day option does not continue socket_set: %+v", day.Authority)
	}
	if len(day.Authority) < 2 || day.Authority[0].Kind != hitl.AuthorityGrant ||
		day.Authority[0].Grant == nil || day.Authority[0].Grant.Scope != hitl.ApprovalGrantScopeOnce ||
		day.Authority[0].Grant.Predicate.Socket == nil {
		t.Fatalf("project-day authority = %+v, want current-call once grant then durable grant", day.Authority)
	}
	sawGrant := false
	for _, delta := range day.Authority {
		if delta.Kind == hitl.AuthorityGrant && delta.Grant != nil && delta.Grant.Scope != hitl.ApprovalGrantScopeOnce {
			sawGrant = true
		}
	}
	if !sawGrant {
		t.Fatalf("project-day option dropped the reusable grant: %+v", day.Authority)
	}
}

func TestSocketGenericGrantOnlyDoesNotContinue(t *testing.T) {
	action := socketPlanAction()
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{{
		ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock",
	}})
	day := offers[0]
	if len(day.Authority) != 1 || day.Authority[0].Kind != hitl.AuthorityGrant {
		t.Fatalf("fixture changed: project-day offer authority = %+v", day.Authority)
	}
	presentation, reasons := socketPlanPresentation()
	_, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectSocketSet, Title: "Allow local services",
		Targets: []hitl.ApprovalTarget{{Kind: "socket", Label: "/var/run/docker.sock"}},
	}, presentation, reasons, []hitl.ApprovalOption{hitl.GrantOption(day)}, hitl.FaceContext{})
	if err == nil || !strings.Contains(err.Error(), "cannot continue its held subject") {
		t.Fatalf("generic-grant-only day option should fail Validate, got %v", err)
	}
}
