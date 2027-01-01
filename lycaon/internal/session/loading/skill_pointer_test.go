package loading

import (
	"context"
	"math"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPointRequiresOneQualifiedCatalogMatch(t *testing.T) {
	roster := []skills.Skill{{Name: "first"}, {Name: "second", Description: "Does the\nsecond thing."}}
	for _, tc := range []struct {
		name                     string
		score, threshold, margin float64
		want                     bool
	}{
		{"below", 3.39, 3.4, 0, false}, {"at", 3.4, 3.4, 0, true}, {"disabled", 4, 0, 0, false}, {"invalid", math.NaN(), 3.4, 0, false}, {"infinite", math.Inf(1), 3.4, 0, false},
		{"clear lead", 3.5, 3.2, 0.3, true}, {"close second", 3.5, 3.2, 1.6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranking := turnload.Ranking{Ranks: []turnload.SkillRank{{Name: "second", Score: tc.score}, {Name: "first", Score: 2}}}
			got := ranking.Point(roster, turnload.SkillPointerSpec{PointerAt: tc.threshold, Margin: tc.margin}, "")
			if (got != nil) != tc.want {
				t.Fatalf("pointer=%+v", got)
			}
			if got != nil && *got != (turnload.SkillPointer{Name: "second", Purpose: "Does the second thing.", Score: tc.score}) {
				t.Fatalf("pointer=%+v", got)
			}
		})
	}
	unavailable := turnload.Ranking{Ranks: []turnload.SkillRank{{Name: "unavailable", Score: 4}}}
	if got := unavailable.Point(roster, turnload.SkillPointerSpec{PointerAt: 3.4}, ""); got != nil {
		t.Fatalf("named a skill outside the effective catalog: %+v", got)
	}
}

func TestSelectSkillGatesStockSkillsByTurnOfferedTools(t *testing.T) {
	roster := []skills.Skill{
		{
			Name:        "review-accessibility",
			Description: "Audit the rendered web page for accessibility.",
			Body:        "Use `measure_page` and `page_open` to inspect the live page, and optionally {% if profile_has_capture_page %}`capture_page`{% endif %}.",
		},
		{
			Name:         "user-skill",
			Description:  "Custom project skill.",
			Body:         "Use `measure_page` to inspect the page.",
			UserProvided: true,
		},
	}
	spec := turnload.Catalog{Turn: turnload.TurnSpec{DeadlineMS: 500, Skills: turnload.SkillPointerSpec{PointerAt: 3.4, Margin: 0.3}}}
	sess := &api.Session{ID: "s1"}

	// Absent required tools exclude the stock skill.
	m := &Service{
		hostFacts: testHostFacts,
		Ledger:    turnload.NewLedger(),
		decider:   &decidetest.Fake{Scores: []float64{3.8}},
		skills: func(context.Context, *api.Session, string, []string) ([]skills.Skill, []extpacks.Diagnostic) {
			return roster[:1], nil
		},
	}
	decision := &Decision{
		catalog:  spec,
		floor:    []string{"command", "read", "skills_read"},
		decision: turnload.Decision{Tools: map[string]float64{"edit": 0.8, "write": 0.9}},
	}
	m.selectSkill(t.Context(), sess, "coordinator", "make a graphical web page tic tac toe", decision)
	if decision.pointer != nil {
		t.Fatalf("stock skill with unoffered required tools was named: %+v", decision.pointer)
	}

	// Offered required tools admit the stock skill even when optional tools are absent.
	m.Ledger.Activate(sess.ID, []string{"measure_page"}, "measure page geometry")
	decision = &Decision{
		catalog:  spec,
		floor:    []string{"command", "read", "skills_read"},
		decision: turnload.Decision{Tools: map[string]float64{"page_open": 0.9}},
	}
	m.selectSkill(t.Context(), sess, "coordinator", "audit the web page accessibility", decision)
	if decision.pointer == nil || decision.pointer.Name != "review-accessibility" {
		t.Fatalf("eligible stock skill was not selected: %+v", decision.pointer)
	}

	// User-provided skills remain eligible regardless of offered tools.
	m.Ledger = turnload.NewLedger()
	m.skills = func(context.Context, *api.Session, string, []string) ([]skills.Skill, []extpacks.Diagnostic) {
		return roster[1:], nil
	}
	decision = &Decision{
		catalog: spec,
		floor:   []string{"command", "skills_read"},
	}
	m.selectSkill(t.Context(), sess, "coordinator", "custom project workflow", decision)
	if decision.pointer == nil || decision.pointer.Name != "user-skill" {
		t.Fatalf("user-provided skill was blocked by tool gating: %+v", decision.pointer)
	}

	// A turn that cannot read skills is told about none.
	decision = &Decision{catalog: spec, floor: []string{"command"}}
	m.selectSkill(t.Context(), sess, "coordinator", "custom project workflow", decision)
	if decision.pointer != nil {
		t.Fatalf("named a skill the turn cannot read: %+v", decision.pointer)
	}
}

func TestTurnDecisionHoldsEnginePriorityAcrossBothCalls(t *testing.T) {
	fake := &decidetest.Fake{Scores: []float64{3.8}}
	m := &Service{
		hostFacts: testHostFacts,
		Ledger:    turnload.NewLedger(),
		decider:   fake,
		skills: func(context.Context, *api.Session, string, []string) ([]skills.Skill, []extpacks.Diagnostic) {
			return []skills.Skill{{Name: "user-skill", Description: "Custom project skill.", Body: "Do the work.", UserProvided: true}}, nil
		},
	}
	decision := &Decision{
		catalog: turnload.Catalog{Turn: turnload.TurnSpec{DeadlineMS: 500, Skills: turnload.SkillPointerSpec{PointerAt: 3.4, Margin: 0.3}}},
		floor:   []string{"command", "skills_read"},
	}
	candidates := turnload.ToolCandidates([]turnload.ToolCard{{Name: "edit", Description: "Edit a file."}})
	m.decideTurn(t.Context(), &api.Session{ID: "s1"}, "coordinator", "custom project workflow", decision, candidates)
	want := []string{"hold", "decide", "rank", "release"}
	if len(fake.Calls) != len(want) {
		t.Fatalf("calls=%v want %v", fake.Calls, want)
	}
	for i, call := range want {
		if fake.Calls[i] != call {
			t.Fatalf("calls=%v want %v", fake.Calls, want)
		}
	}
}

// testHostFacts is a one-root session with the shipped profiles.
func testHostFacts(context.Context, *api.Session, string) (prompts.HostFacts, error) {
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return prompts.HostFacts{}, err
	}
	return prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true}, nil
}
