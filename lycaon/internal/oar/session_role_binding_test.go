package oar

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
)

func TestSessionRoleBindingRequiredFromDeclaration(t *testing.T) {
	decl := InstalledEngineDeclaration()
	env, err := decl.Environment()
	if err != nil {
		t.Fatalf("decl.Environment: %v", err)
	}
	bindings, err := HostBindings(decl)
	if err != nil {
		t.Fatalf("HostBindings: %v", err)
	}
	roleBindings := bindings.facts[SessionRoleFactName]
	if len(roleBindings) != 1 {
		t.Fatalf("facts[%s] = %d, want 1", SessionRoleFactName, len(roleBindings))
	}
	if roleBindings[0].Source.Symbol != SessionRoleSourceSymbol {
		t.Fatalf("Source.Symbol = %q, want %q", roleBindings[0].Source.Symbol, SessionRoleSourceSymbol)
	}
	if !roleBindings[0].Applicability.AllApplicableAnchors {
		t.Fatalf("expected AllApplicableAnchors=true for %s", SessionRoleFactName)
	}

	// Omitting the session-role registration must fail assembly because the
	// required set is derived independently from decl and env.
	regs, err := buildHostBindingRegistrations(decl, env)
	if err != nil {
		t.Fatalf("buildHostBindingRegistrations: %v", err)
	}
	withoutRole := make([]BindingRegistration, 0, len(regs))
	for _, r := range regs {
		if r.Kind == BindingKindFact && r.Name == SessionRoleFactName {
			continue
		}
		withoutRole = append(withoutRole, r)
	}
	if _, err := assembleHostBindings(decl, env, withoutRole); err == nil || !strings.Contains(err.Error(), SessionRoleFactName) {
		t.Fatalf("assembleHostBindings without %s = %v, want error naming %s", SessionRoleFactName, err, SessionRoleFactName)
	}
}

func TestSessionRoleClosedVocabularyDerivedOnce(t *testing.T) {
	roles := AllSessionRoles()
	if len(roles) == 0 {
		t.Fatal("AllSessionRoles returned empty slice")
	}
	// Mutating the returned slice must not alter the canonical vocabulary.
	roles[0] = "tampered"
	fresh := AllSessionRoles()
	if fresh[0] == "tampered" {
		t.Fatal("AllSessionRoles returned a shared backing slice")
	}
	for _, role := range fresh {
		if !IsValidSessionRole(role) {
			t.Errorf("IsValidSessionRole(%q) = false, want true", role)
		}
		if err := ValidateConditionFactValues(`paintedwolf.session_role == "`+role+`"`, nil); err != nil {
			t.Errorf("ValidateConditionFactValues(%q) = %v", role, err)
		}
	}
	for _, invalid := range []string{"", "admin", "reviewer", "tampered", "COORDINATOR"} {
		if IsValidSessionRole(invalid) {
			t.Errorf("IsValidSessionRole(%q) = true, want false", invalid)
		}
		if invalid != "" {
			if err := ValidateConditionFactValues(`paintedwolf.session_role == "`+invalid+`"`, nil); err == nil {
				t.Errorf("ValidateConditionFactValues(%q) accepted undeclared role", invalid)
			}
		}
	}
}

func TestSessionRolePublicationRejectsRawBypasses(t *testing.T) {
	decl := InstalledEngineDeclaration()

	t.Run("observation_data_and_published_cannot_spoof", func(t *testing.T) {
		gc := NewGuardContext()
		gc.Anchor = AnchorToolPreInvoke
		gc.ObservationData = map[string]any{"session_role": SessionRoleWorker}
		gc.Published = map[string]any{SessionRoleFactName: SessionRoleCoordinator}
		pub, act, err := publishOccurrence(gc, decl)
		if err != nil {
			t.Fatalf("publishOccurrence: %v", err)
		}
		if pub.Present(SessionRoleFactName) {
			t.Fatalf("Present(%s) = true, want false when observation is absent", SessionRoleFactName)
		}
		if got := pub.AuthorityOf(SessionRoleFactName); got != 0 {
			t.Fatalf("AuthorityOf(%s) = %v, want 0", SessionRoleFactName, got)
		}
		if got := pub.writtenBy[SessionRoleFactName]; got != "" {
			t.Fatalf("writtenBy[%s] = %q, want empty", SessionRoleFactName, got)
		}
		if val, ok := act[SessionRoleFactName]; ok {
			t.Fatalf("activation[%s] = %v (present), want absent", SessionRoleFactName, val)
		}
	})

	t.Run("authoritative_observation_beats_spoofed_maps", func(t *testing.T) {
		gc := NewGuardContext()
		gc.Anchor = AnchorToolPreInvoke
		gc.ObserveSessionRole("sess-1", "parent-1")
		gc.ObservationData = map[string]any{"session_role": SessionRoleCoordinator}
		gc.Published = map[string]any{SessionRoleFactName: SessionRoleCoordinator}
		pub, act, err := publishOccurrence(gc, decl)
		if err != nil {
			t.Fatalf("publishOccurrence: %v", err)
		}
		if !pub.Present(SessionRoleFactName) {
			t.Fatalf("Present(%s) = false, want true", SessionRoleFactName)
		}
		if got := pub.AuthorityOf(SessionRoleFactName); got != AuthorityEngine {
			t.Fatalf("AuthorityOf(%s) = %v, want %v", SessionRoleFactName, got, AuthorityEngine)
		}
		if got := pub.writtenBy[SessionRoleFactName]; got != SessionRoleSourceSymbol {
			t.Fatalf("writtenBy[%s] = %q, want %q", SessionRoleFactName, got, SessionRoleSourceSymbol)
		}
		if got, ok := act[SessionRoleFactName].(string); !ok || got != SessionRoleWorker {
			t.Fatalf("session_role = %q (ok=%v), want %q", got, ok, SessionRoleWorker)
		}
	})

	t.Run("unauthenticated_observation_rejected", func(t *testing.T) {
		gc := NewGuardContext()
		gc.Anchor = AnchorToolPreInvoke
		gc.SessionRoleObservation = &SessionRoleObservation{
			sourceSymbol:  SessionRoleSourceSymbol,
			role:          SessionRoleWorker,
			authenticated: false,
		}
		if _, err := activationWithDeclaration(gc, decl); err == nil || !strings.Contains(err.Error(), "unauthenticated") {
			t.Fatalf("activationWithDeclaration(unauthenticated) = %v, want unauthenticated error", err)
		}
	})

	t.Run("undeclared_role_rejected", func(t *testing.T) {
		gc := NewGuardContext()
		gc.Anchor = AnchorToolPreInvoke
		gc.SessionRoleObservation = &SessionRoleObservation{
			sourceSymbol:  SessionRoleSourceSymbol,
			role:          "rogue_role",
			authenticated: true,
		}
		if act, err := activationWithDeclaration(gc, decl); err == nil || act != nil {
			t.Fatalf("activationWithDeclaration(rogue_role) = (act=%v, err=%v), want refusal with nil activation", act != nil, err)
		}
	})

	t.Run("wrong_source_symbol_rejected", func(t *testing.T) {
		gc := NewGuardContext()
		gc.Anchor = AnchorToolPreInvoke
		gc.SessionRoleObservation = &SessionRoleObservation{
			sourceSymbol:  ReviewDetailSourceSymbol,
			role:          SessionRoleWorker,
			authenticated: true,
		}
		if _, err := activationWithDeclaration(gc, decl); err == nil {
			t.Fatal("activationWithDeclaration(wrong source symbol) = nil, want error")
		}
	})
}

func TestSessionRoleSameTypeSwapAndCompiledRuleEvaluation(t *testing.T) {
	coordRule := &Rule{
		ID:          "ROLE_COORDINATOR_HIT",
		Kind:        KindPolicy,
		Anchor:      AnchorToolPreInvoke,
		When:        `paintedwolf.session_role == "coordinator"`,
		Effect:      oarcore.EffectBlock,
		Enforcement: "enforce",
	}
	workerRule := &Rule{
		ID:          "ROLE_WORKER_HIT",
		Kind:        KindPolicy,
		Anchor:      AnchorToolPreInvoke,
		When:        `paintedwolf.session_role == "worker"`,
		Effect:      oarcore.EffectBlock,
		Enforcement: "enforce",
	}
	rs := NewRuleSet([]*Rule{coordRule, workerRule})
	pipe := NewGuardPipeline(rs, nil, NewCounterStore())
	pipe.EnableAnchor(AnchorToolPreInvoke)

	// Independently vary sibling string fields and swap sessionID vs parentID
	// to prove paintedwolf.session_role reads only the parent-link relationship.
	cases := []struct {
		name      string
		sessionID string
		parentID  string
		posture   string
		mode      string
		surface   string
		wantCode  string
		wantRole  string
	}{
		{
			name:      "coordinator_with_worker_labeled_siblings",
			sessionID: "worker-looking-id",
			parentID:  "",
			posture:   "worker",
			mode:      "worker",
			surface:   "worker",
			wantCode:  "ROLE_COORDINATOR_HIT",
			wantRole:  SessionRoleCoordinator,
		},
		{
			name:      "worker_swapped_parent_and_session_ids",
			sessionID: "coordinator-looking-id",
			parentID:  "root-parent",
			posture:   "coordinator",
			mode:      "coordinator",
			surface:   "coordinator",
			wantCode:  "ROLE_WORKER_HIT",
			wantRole:  SessionRoleWorker,
		},
		{
			name:      "worker_with_parent_only_swapped_empty_session_id",
			sessionID: "",
			parentID:  "worker-looking-id",
			posture:   "build",
			mode:      "auto",
			surface:   "coordinator",
			wantCode:  "ROLE_WORKER_HIT",
			wantRole:  SessionRoleWorker,
		},
		{
			name:      "unscoped_neither_session_nor_parent",
			sessionID: "",
			parentID:  "",
			posture:   "build",
			mode:      "auto",
			surface:   "coordinator",
			wantCode:  "",
			wantRole:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.Session.SessionID = tc.sessionID
			gc.Session.SessionPosture = tc.posture
			gc.Session.SessionMode = tc.mode
			gc.Session.Surface = tc.surface
			gc.ObserveSessionRole(tc.sessionID, tc.parentID)
			if got := gc.SessionRole(); got != tc.wantRole {
				t.Fatalf("SessionRole() = %q, want %q", got, tc.wantRole)
			}
			res, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gc)
			if err != nil {
				t.Fatalf("EvaluateBlock: %v", err)
			}
			gotCode := ""
			if res.Decision != nil {
				gotCode = res.Decision.Code
			}
			if gotCode != tc.wantCode {
				t.Fatalf("decision code = %q, want %q", gotCode, tc.wantCode)
			}
		})
	}
}

func TestSessionRoleAbsenceDiagnosticInvalidAndRealEvaluation(t *testing.T) {
	decl := InstalledEngineDeclaration()
	rules := []Rule{
		{
			ID: "session-role-empty-default", Anchor: AnchorToolPreInvoke,
			When: `paintedwolf.session_role == ""`,
			Action: Action{
				Type:   oarcore.ActionReject,
				Code:   "ROLE_EMPTY_DEFAULT",
				Reason: "session role defaulted to empty",
			},
			Enforcement: "enforce", OnError: "fail_closed",
		},
		{
			ID: "session-role-coordinator-hit", Anchor: AnchorToolPreInvoke,
			When: `paintedwolf.session_role == "coordinator"`,
			Action: Action{
				Type:   oarcore.ActionReject,
				Code:   "ROLE_COORDINATOR_HIT",
				Reason: "coordinator role matched",
			},
			Enforcement: "enforce", OnError: "fail_closed",
		},
		{
			ID: "session-role-worker-hit", Anchor: AnchorToolPreInvoke,
			When: `paintedwolf.session_role == "worker"`,
			Action: Action{
				Type:   oarcore.ActionReject,
				Code:   "ROLE_WORKER_HIT",
				Reason: "worker role matched",
			},
			Enforcement: "enforce", OnError: "fail_closed",
		},
	}
	pipe, err := NewGuardPipeline(rules, nil)
	if err != nil {
		t.Fatalf("NewGuardPipeline: %v", err)
	}

	cases := []struct {
		name          string
		setup         func(*GuardContext)
		wantErr       bool
		wantPresent   bool
		wantAuthority FactAuthority
		wantWrittenBy string
		wantVal       string
		wantCode      string
		wantErrored   bool
	}{
		{
			name:          "absent",
			setup:         func(*GuardContext) {},
			wantPresent:   false,
			wantAuthority: 0,
			wantWrittenBy: "",
			wantCode:      "ROLE_EMPTY_DEFAULT",
		},
		{
			name: "diagnostic_only",
			setup: func(gc *GuardContext) {
				gc.ObservationData = map[string]any{"session_role": SessionRoleWorker}
				gc.Published = map[string]any{SessionRoleFactName: SessionRoleCoordinator}
			},
			wantPresent:   false,
			wantAuthority: 0,
			wantWrittenBy: "",
			wantCode:      "ROLE_EMPTY_DEFAULT",
		},
		{
			name: "invalid",
			setup: func(gc *GuardContext) {
				gc.SessionRoleObservation = &SessionRoleObservation{
					sourceSymbol:  SessionRoleSourceSymbol,
					role:          "rogue_role",
					authenticated: true,
				}
			},
			wantErr:     true,
			wantErrored: true,
		},
		{
			name: "real_worker",
			setup: func(gc *GuardContext) {
				gc.ObserveWorkerSessionRole()
			},
			wantPresent:   true,
			wantAuthority: AuthorityEngine,
			wantWrittenBy: SessionRoleSourceSymbol,
			wantVal:       SessionRoleWorker,
			wantCode:      "ROLE_WORKER_HIT",
		},
		{
			name: "real_coordinator",
			setup: func(gc *GuardContext) {
				gc.ObserveCoordinatorSessionRole()
			},
			wantPresent:   true,
			wantAuthority: AuthorityEngine,
			wantWrittenBy: SessionRoleSourceSymbol,
			wantVal:       SessionRoleCoordinator,
			wantCode:      "ROLE_COORDINATOR_HIT",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.Anchor = AnchorToolPreInvoke
			tc.setup(gc)

			pub, act, err := publishOccurrence(gc, decl)
			if tc.wantErr {
				if err == nil || pub != nil || act != nil {
					t.Fatalf("publishOccurrence = (pub=%v, act=%v, err=%v), want refusal with nil pub and nil act", pub != nil, act != nil, err)
				}
			} else {
				if err != nil {
					t.Fatalf("publishOccurrence: %v", err)
				}
				if got := pub.Present(SessionRoleFactName); got != tc.wantPresent {
					t.Fatalf("Present(%s) = %v, want %v", SessionRoleFactName, got, tc.wantPresent)
				}
				if got := pub.AuthorityOf(SessionRoleFactName); got != tc.wantAuthority {
					t.Fatalf("AuthorityOf(%s) = %v, want %v", SessionRoleFactName, got, tc.wantAuthority)
				}
				if got := pub.writtenBy[SessionRoleFactName]; got != tc.wantWrittenBy {
					t.Fatalf("writtenBy[%s] = %q, want %q", SessionRoleFactName, got, tc.wantWrittenBy)
				}
				val, presentInMap := act[SessionRoleFactName]
				if presentInMap != tc.wantPresent {
					t.Fatalf("activation[%s] present=%v (val=%v), want %v", SessionRoleFactName, presentInMap, val, tc.wantPresent)
				}
				if tc.wantPresent && val != tc.wantVal {
					t.Fatalf("activation[%s] = %v, want %q", SessionRoleFactName, val, tc.wantVal)
				}
			}

			res, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gc)
			if err != nil {
				t.Fatalf("EvaluateBlock: %v", err)
			}
			if tc.wantErrored {
				if res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
					t.Fatalf("invalid role must fail closed with EffectBlock, got %+v", res.Decision)
				}
				if len(res.Trace.Entries) == 0 || res.Trace.Entries[0].Outcome != TraceErrored {
					t.Fatalf("expected TraceErrored in trace, got %+v", res.Trace.Entries)
				}
				return
			}
			if res.Decision == nil || res.Decision.Code != tc.wantCode {
				t.Fatalf("EvaluateBlock decision = %+v, want code %q", res.Decision, tc.wantCode)
			}
		})
	}
}
