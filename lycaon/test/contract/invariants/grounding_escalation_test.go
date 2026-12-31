package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

const modeAwareReader = "package reader\ntype guard interface{ IsEscalated(string) bool }\nfunc check(g guard) bool { return g.IsEscalated(\"s1\") }\n"

var groundingEscalationTree = map[string]string{
	"lycaon/internal/coordinator/loopwake/admission.go": modeAwareReader,
	"lycaon/internal/session/promptsource/loop.go":      modeAwareReader,
	"lycaon/internal/session/turnexecution/run.go":      modeAwareReader,
	"lycaon/internal/toolhost/grounding_service.go":     modeAwareReader,
	"lycaon/internal/grounding/state.go":                "package grounding\n\ntype StateStore struct{}\n\nfunc (*StateStore) IsEscalated(string) bool { return false }\n",
	"lycaon/internal/coordinator/grounding/ambient.go": "package coordgrounding\n\n" +
		"type cb struct{ EscalateMode string }\ntype cfg struct{ CircuitBreaker cb }\ntype state struct{}\n" +
		"func (*state) IsEscalated(string) bool { return false }\n" +
		"type AmbientGroundingCoordinator struct{ Config cfg; State *state }\n" +
		"func (g *AmbientGroundingCoordinator) IsEscalated(id string) bool {\n" +
		"\tif g.Config.CircuitBreaker.EscalateMode != \"block\" { return false }\n" +
		"\treturn g.State.IsEscalated(id)\n}\n",
	"lycaon/cmd/stub/main.go": "package main\n\nfunc main() {}\n",
	"lycaon/pkg/stub/stub.go": "package stub\n",
}

func TestBlockingEscalationReads(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "blocking-escalation-reads-are-mode-aware")

	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {
			rule:  rule,
			files: groundingEscalationTree,
			want:  invariantstest.Passes,
		},
		"seeded violation unregistered caller": {
			rule: rule,
			files: invariantstest.With(groundingEscalationTree, map[string]string{
				"lycaon/internal/unregistered/gate.go": "package unregistered\n\n" +
					"type checker interface{ IsEscalated(string) bool }\n" +
					"func block(c checker) bool { return c.IsEscalated(\"s1\") }\n",
			}),
			want: invariantstest.Violates,
		},
		"seeded violation mode-unaware IsEscalated": {
			rule: rule,
			files: invariantstest.With(groundingEscalationTree, map[string]string{
				"lycaon/internal/coordinator/grounding/ambient.go": "package coordgrounding\n\n" +
					"type state struct{}\nfunc (*state) IsEscalated(string) bool { return false }\n" +
					"type AmbientGroundingCoordinator struct{ State *state }\n" +
					"func (g *AmbientGroundingCoordinator) IsEscalated(id string) bool { return g.State.IsEscalated(id) }\n",
			}),
			want: invariantstest.Violates,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if name == "seeded violation unregistered caller" {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/unregistered/gate.go", 4, 37, invariants.ID{Call: "check", Finding: "violation", Key: "internal/unregistered/gate.go"})
			}
		})
	}
}
