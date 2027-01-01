package settings_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// frozenNonSecretTitles lists stable non-secret ladder labels.
var frozenNonSecretTitles = map[string]bool{
	hitl.TitleAllowOnce:           true,
	hitl.TitleAllowFor1Day:        true,
	hitl.TitleAllowForThisChat:    true,
	hitl.TitleAllowForThisProject: true,
	hitl.TitleAllowOnThisDevice:   true,
	hitl.TitleQuietForThisChat:    true,

	hitl.TitleAllowCommandNetworkForThisChat: true,
}

func checkDurationTitleAssociation(t *testing.T, label string, kind hitl.ApprovalOptionKind, rung hitl.ApprovalOptionRung, scope hitl.ApprovalGrantScope, title string, ttlSeconds int) {
	t.Helper()
	if !frozenNonSecretTitles[title] {
		t.Fatalf("%s: title %q not in frozen set", label, title)
	}
	if kind == hitl.ApprovalOptionQuiet {
		if rung != hitl.ApprovalRungChat || title != hitl.TitleQuietForThisChat {
			t.Fatalf("%s: quiet option = (rung=%q title=%q), want chat quiet title", label, rung, title)
		}
		return
	}
	switch rung {
	case hitl.ApprovalRungOnce:
		if title != hitl.TitleAllowOnce {
			t.Fatalf("%s: once rung title = %q, want %q", label, title, hitl.TitleAllowOnce)
		}
	case hitl.ApprovalRungDay:
		if title != hitl.TitleAllowFor1Day {
			t.Fatalf("%s: day rung title = %q, want %q", label, title, hitl.TitleAllowFor1Day)
		}
		if scope != hitl.ApprovalGrantScopeChat && scope != hitl.ApprovalGrantScopeProject {
			t.Fatalf("%s: day rung scope = %q, want chat or project", label, scope)
		}
		if ttlSeconds != hitl.DayRungTTLSeconds {
			t.Fatalf("%s: day rung ttl_seconds = %d, want %d", label, ttlSeconds, hitl.DayRungTTLSeconds)
		}
	case hitl.ApprovalRungChat:
		if title != hitl.TitleAllowForThisChat && title != hitl.TitleAllowCommandNetworkForThisChat {
			t.Fatalf("%s: chat rung title = %q, want chat title", label, title)
		}
		if scope != hitl.ApprovalGrantScopeChat {
			t.Fatalf("%s: chat rung scope = %q, want chat", label, scope)
		}
		if ttlSeconds != 0 {
			t.Fatalf("%s: chat rung ttl_seconds = %d, want 0", label, ttlSeconds)
		}
	case hitl.ApprovalRungProject:
		if title != hitl.TitleAllowForThisProject {
			t.Fatalf("%s: project rung title = %q, want %q", label, title, hitl.TitleAllowForThisProject)
		}
		if scope != hitl.ApprovalGrantScopeProject {
			t.Fatalf("%s: project rung scope = %q, want project", label, scope)
		}
	case hitl.ApprovalRungDevice:
		if title != hitl.TitleAllowOnThisDevice {
			t.Fatalf("%s: device rung title = %q, want %q", label, title, hitl.TitleAllowOnThisDevice)
		}
		if scope != hitl.ApprovalGrantScopeDevice {
			t.Fatalf("%s: device rung scope = %q, want device", label, scope)
		}
	default:
		t.Fatalf("%s: unexpected rung %q with title %q", label, rung, title)
	}
}

// TestPlanOptionTitlesAreFrozen sweeps every ordinary ladder mint site.
func TestPlanOptionTitlesAreFrozen(t *testing.T) {
	store := ladderTitleStore(t)
	approvals := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "network",
			Args: map[string]any{"host": "api.example.com"},
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-titles",
			ProjectID:  "proj-titles",
			ProjectDir: "/tmp/proj",
		},
	}
	checkOffers := func(label string, offers []hitl.ApprovalGrantOffer) {
		t.Helper()
		if len(offers) == 0 {
			t.Fatalf("%s: empty ladder", label)
		}
		for _, offer := range offers {
			ttl := offer.TTLSeconds
			if ttl == 0 {
				ttl = offer.Grant.TTLSeconds
			}
			title := offer.Title
			// A grant of every command of a kind says so on its button.
			if category := offer.Grant.Predicate.Category; category == hitl.ApprovalGrantCategoryExecutionCapability || category == hitl.ApprovalGrantCategoryDirectIP {
				bare := map[string]string{offer.Grant.Predicate.ChatTitle(): hitl.TitleAllowForThisChat, offer.Grant.Predicate.DayTitle(): hitl.TitleAllowFor1Day}[title]
				if !offer.Disabled && (bare == "" || bare == title) {
					t.Fatalf("%s: the choice %q does not say that it covers %q", label, title, offer.Coverage)
				}
				if bare != "" {
					title = bare
				}
			}
			checkDurationTitleAssociation(t, label, hitl.ApprovalOptionLease, offer.Rung, offer.Scope, title, ttl)
			if offer.Grant.Title != "" && offer.Grant.Title != offer.Title {
				t.Fatalf("%s: rung %q grant title %q differs from offer title %q", label, offer.Rung, offer.Grant.Title, offer.Title)
			}
		}
	}

	result := &hitl.ApprovalResult{Decision: &gate.Decision{Primary: api.GateUserRule}}
	hostOffers, offerErr := approvals.GrantOffers(action, result)
	testutil.FailErr(t, "build approval offers", offerErr)
	checkOffers("host", hostOffers)

	pathAction := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{"/tmp/proj/a.txt"},
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-titles",
			ProjectID:  "proj-titles",
			ProjectDir: "/tmp/proj",
		},
	}
	pathOffers, offerErr := settings.GrantedPathOffers(pathAction, gate.FileTarget{
		Path: "/tmp/proj/a.txt", Mode: gate.ModeWrite,
	}, &gate.Decision{Primary: api.GateSensitiveLocation}, nil)
	testutil.FailErr(t, "build approval offers", offerErr)
	checkOffers("path", pathOffers)

	cmd := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "git status"},
		},
		Presentation: hitl.ActionPresentation{
			Command: "git status",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-titles",
			ProjectID:  "proj-titles",
			ProjectDir: "/tmp/proj",
		},
	}
	exactOffers, offerErr := approvals.GrantOffers(cmd, &hitl.ApprovalResult{
		Decision: &gate.Decision{Primary: api.GateExplicitApprovalRequest},
	})
	testutil.FailErr(t, "build approval offers", offerErr)
	checkOffers("exact action", exactOffers)

	checkOffers("socket", capabilitygrants.SocketExecutionGrantOffers(cmd, []confine.SocketGrant{{
		ApprovedPath: "/tmp/svc.sock", ResolvedPath: "/private/tmp/svc.sock",
	}}))

	checkOffers("direct ip", capabilitygrants.DirectIPExecutionGrantOffers(cmd, hitl.DirectIPLease{
		ActionDigest: "action-a", RequestDigest: "req-a", ConfinementDigest: "conf-a",
		DeclaredDestinations: []string{"udp://1.2.3.4:123"}, CommandSummary: "ntpdate",
	}))

	for capability, open := range map[hitl.ExecutionCapability]func(*hitl.ActionExecution){
		hitl.ExecutionCapabilityHostExecution:   func(e *hitl.ActionExecution) { e.Contained.HostExecution = true },
		hitl.ExecutionCapabilityProcessControl:  func(e *hitl.ActionExecution) { e.Contained.ProcessControl = true },
		hitl.ExecutionCapabilityCredentialStore: func(e *hitl.ActionExecution) { e.Contained.CredentialStore = true },
		hitl.ExecutionCapabilityProcessList:     func(e *hitl.ActionExecution) { e.ProcessAccess = gate.ProcessAccessList },
		hitl.ExecutionCapabilityProcessSignal:   func(e *hitl.ActionExecution) { e.ProcessAccess = gate.ProcessAccessSignal },
	} {
		opened := cmd
		open(&opened.Execution)
		offers, err := approvals.GrantOffers(opened, &hitl.ApprovalResult{Decision: &gate.Decision{
			Primary: api.GateUnobservedChannel,
			Cited:   []gate.Fact{{Gate: api.GateUnobservedChannel, Key: gate.FactBoundaryExecution, Value: string(capability), Source: "host"}},
		}})
		testutil.FailErr(t, "build approval offers", err)
		if len(offers) == 0 || offers[0].Grant.Predicate.Pattern != string(capability) {
			t.Fatalf("offers for %s = %+v", capability, offers)
		}
		checkOffers(string(capability), offers)
	}

	hr := action
	hr.Resources.HostResources = []string{"camera"}
	resourceOffers, offerErr := approvals.GrantOffers(hr, &hitl.ApprovalResult{
		Decision: &gate.Decision{Primary: api.GateUserRule}, HostResourceApproval: true,
	})
	testutil.FailErr(t, "build approval offers", offerErr)
	checkOffers("host resource card", resourceOffers)

	quiet := hitl.QuietOptions(cmd, &gate.Decision{
		Primary:   api.GateAuthorityMisuse,
		ReasonKey: "authority_misuse:aws-cli/s3-remove-bucket",
	}, nil, nil)
	if len(quiet) == 0 {
		t.Fatal("quiet ladder empty")
	}
	for _, opt := range quiet {
		checkDurationTitleAssociation(t, "quiet", opt.Kind, opt.Rung, opt.Scope, opt.Title, 0)
		if len(opt.Authority) == 0 {
			t.Fatalf("quiet: option %q has no authority entries", opt.ID)
		}
		for _, delta := range opt.Authority {
			if delta.Kind != hitl.AuthorityAskQuiet || delta.ChatSessionID != "sess-titles" {
				t.Fatalf("quiet: option %q authority = %+v, want AuthorityAskQuiet for sess-titles", opt.ID, delta)
			}
		}
	}

	pathPlan, err := hitl.PathAccessPlan(
		[]pathgrant.Subject{{Path: pathgrant.Canonical("/tmp/proj/a.txt"), Access: pathgrant.AccessWrite, Requested: "/tmp/proj/a.txt"}},
		pathAction,
		hitl.WithPathDecision(&gate.Decision{
			Primary: api.GateSensitiveLocation,
			Posture: gate.PostureBalanced,
			Cited:   []gate.Fact{{Gate: api.GateSensitiveLocation, Key: "path", Value: "/tmp/proj/a.txt", Source: "host"}},
		}),
	)
	testutil.FailErr(t, "hitl.PathAccessPlan", err)
	if len(pathPlan.Options) == 0 {
		t.Fatal("path access plan ladder empty")
	}
	for _, opt := range pathPlan.Options {
		ttl := 0
		if len(opt.Authority) > 0 && opt.Authority[0].Grant != nil {
			ttl = opt.Authority[0].TTLSeconds
			if ttl == 0 {
				ttl = opt.Authority[0].Grant.TTLSeconds
			}
			if opt.Authority[0].Grant.Title != "" && opt.Authority[0].Grant.Title != opt.Title {
				t.Fatalf("path_access: rung %q grant title %q differs from option title %q", opt.Rung, opt.Authority[0].Grant.Title, opt.Title)
			}
		}
		checkDurationTitleAssociation(t, "path_access", opt.Kind, opt.Rung, opt.Scope, opt.Title, ttl)
	}
}

// TestTwoSubjectCardsCarryGroups pins absorbed and host-resource second ladders.
func TestTwoSubjectCardsCarryGroups(t *testing.T) {
	approvals := settings.NewRuleApprovalGate(ladderTitleStore(t), settingstest.EmptySources())
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "network",
			Args: map[string]any{"host": "api.example.com"},
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-groups",
			ProjectID:  "proj-groups",
			ProjectDir: "/tmp/proj",
		},
		Resources: hitl.ActionResources{
			HostResources: []string{"camera"},
		},
	}
	result := &hitl.ApprovalResult{Decision: &gate.Decision{Primary: api.GateUserRule}, HostResourceApproval: true}

	offered, offerErr := approvals.GrantOffers(action, result)
	testutil.FailErr(t, "build approval offers", offerErr)
	var sawHostResources bool
	for _, offer := range offered {
		if offer.Group == hitl.GroupHostResources {
			sawHostResources = true
		}
	}
	if !sawHostResources {
		t.Fatal("host-resource-riding card must tag the second ladder Host resources")
	}

	absorbed, offerErr := approvals.AbsorbedGrantOffers(action, result)
	testutil.FailErr(t, "build approval offers", offerErr)
	if len(absorbed) == 0 {
		t.Fatal("absorbed ladder empty")
	}
	for _, offer := range absorbed {
		if offer.Group != hitl.GroupAlsoAllow && offer.Group != hitl.GroupHostResources {
			t.Fatalf("absorbed offer group = %q, want Also allow or Host resources", offer.Group)
		}
	}
}

func ladderTitleStore(t *testing.T) *settings.ApprovalStore {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	return store
}
