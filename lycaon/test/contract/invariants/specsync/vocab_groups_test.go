package specsync

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestVocabMemberKeyIsInjectiveForEmptyAndLookalikes(t *testing.T) {
	t.Parallel()

	corpus := invariantstest.Fixture(t, map[string]string{
		"docs/openapi/vocab/Sample.yaml":   "name: Sample\n",
		"lycaon/internal/sample/sample.go": "package sample\n\nconst Empty = \"\"\n",
	})

	runCheck := func(yamlMembers, goMembers []string) invariants.Result {
		yamlKeys := make([]string, len(yamlMembers))
		for i, v := range yamlMembers {
			yamlKeys[i] = memberKey(v)
		}
		goKeys := make([]string, len(goMembers))
		for i, v := range goMembers {
			goKeys[i] = memberKey(v)
		}
		return invariants.Evaluate(corpus, invariants.Invariant{
			Name:    "vocab-member-key-injective",
			Claim:   "Empty, whitespace, and literal lookalike vocabulary members remain distinct.",
			Anchors: []invariants.Anchor{invariants.File("docs/openapi/vocab/Sample.yaml")},
			Check: func(r *invariants.Run) {
				r.ExactCoverage("sample_group_members",
					invariants.SetIn("YAML", "docs/openapi/vocab/Sample.yaml", 1, yamlKeys),
					invariants.SetIn("Go", "lycaon/internal/sample/sample.go", 1, goKeys),
				)
			},
		})
	}

	invariantstest.Expect(t, runCheck([]string{"", "shelved"}, []string{"", "shelved"}), invariantstest.Passes, 0)
	invariantstest.Expect(t, runCheck([]string{""}, []string{" "}), invariantstest.Violates, 2)
	invariantstest.Expect(t, runCheck([]string{""}, []string{"<empty>"}), invariantstest.Violates, 2)
	invariantstest.Expect(t, runCheck([]string{""}, []string{`""`}), invariantstest.Violates, 2)
}

func TestGroupedVocabGoConsumerDetectsYAMLDeclaredCopies(t *testing.T) {
	t.Parallel()

	const vocabYAML = `name: State
groups:
  pair: Two ordinary members.
  empty_like: Empty and lookalike members.
values:
  - id: a
    groups: [pair]
  - id: b
    groups: [pair]
  - id: c
  - id: ""
    groups: [empty_like]
  - id: "<empty>"
    groups: [empty_like]
`
	const generatedGo = `package api

type State string

const (
	StateA         State = "a"
	StateB         State = "b"
	StateC         State = "c"
	StateEmpty     State = ""
	StateLookalike State = "<empty>"
)

func (s State) IsPair() bool {
	switch s {
	case StateA, StateB:
		return true
	default:
		return false
	}
}

func StatePairValues() []State {
	return []State{StateA, StateB}
}

func (s State) IsEmptyLike() bool {
	switch s {
	case StateEmpty, StateLookalike:
		return true
	default:
		return false
	}
}

func StateEmptyLikeValues() []State {
	return []State{StateEmpty, StateLookalike}
}
`

	evaluate := func(t *testing.T, generatedGo, consumerGo string) invariants.Result {
		t.Helper()
		corpus := invariantstest.Fixture(t, map[string]string{
			"docs/openapi/vocab/State.yaml":     vocabYAML,
			"lycaon/pkg/api/state.generated.go": generatedGo,
			"lycaon/internal/use/consumer.go":   consumerGo,
		})
		return invariants.Evaluate(corpus, invariants.Invariant{
			Name:    "grouped-vocab-go-consumer",
			Claim:   "Grouped Go vocabularies detect duplicate membership chains and tables from raw YAML IDs.",
			Anchors: []invariants.Anchor{invariants.File("docs/openapi/vocab/State.yaml")},
			Check: func(r *invariants.Run) {
				declared := loadGroupedVocabDecls(r)
				verifyGroupedVocabsGo(r, declared)
			},
		})
	}

	evaluateConsumer := func(t *testing.T, consumerGo string) invariants.Result {
		t.Helper()
		return evaluate(t, generatedGo, consumerGo)
	}

	// Control: uses generated predicate, distinct-receiver comparison, and partial membership.
	control := `package use

import "github.com/lycaon/lycaon/pkg/api"

func ok(one, two api.State) bool {
	if one.IsPair() {
		return true
	}
	distinct := one == api.StateA || two == api.StateB
	partial := one == api.StateA || one == api.StateC
	return distinct || partial
}
`
	invariantstest.Expect(t, evaluateConsumer(t, control), invariantstest.Passes, 0)

	// A generated predicate that names its members but answers no for them carries no group.
	denied := strings.Replace(generatedGo, "return true", "return false", 1)
	if res := evaluate(t, denied, control); len(res.Violations) == 0 {
		t.Fatal("a predicate that denies its own members passes")
	}

	// Duplicate comparison chain for ordinary and empty/lookalike group members.
	chainCopy := `package use

import "github.com/lycaon/lycaon/pkg/api"

func dupChain(s api.State) bool {
	_ = s.IsPair()
	ordinary := s == api.StateA || s == api.StateB
	emptyLike := s == api.StateEmpty || s == api.StateLookalike
	return ordinary || emptyLike
}
`
	chainRes := evaluateConsumer(t, chainCopy)
	invariantstest.Expect(t, chainRes, invariantstest.Violates, 2)
	invariantstest.ExpectSites(t, chainRes.Violations, []invariants.Finding{
		{Call: "check", Name: "violation", File: "lycaon/internal/use/consumer.go", Line: 7, Column: 14, Key: "internal/use/consumer.go:dupChain"},
		{Call: "check", Name: "violation", File: "lycaon/internal/use/consumer.go", Line: 8, Column: 15, Key: "internal/use/consumer.go:dupChain"},
	})

	// Duplicate lookup tables for ordinary and empty/lookalike group members.
	tableCopy := `package use

import "github.com/lycaon/lycaon/pkg/api"

func dupTable(s api.State) bool {
	_ = s.IsPair()
	flags := map[api.State]bool{api.StateA: true, api.StateB: true, api.StateC: false}
	emptySet := map[api.State]struct{}{api.StateEmpty: {}, api.StateLookalike: {}}
	_, hasEmpty := emptySet[s]
	return flags[s] || hasEmpty
}
`
	tableRes := evaluateConsumer(t, tableCopy)
	invariantstest.Expect(t, tableRes, invariantstest.Violates, 2)
	invariantstest.ExpectSites(t, tableRes.Violations, []invariants.Finding{
		{Call: "check", Name: "violation", File: "lycaon/internal/use/consumer.go", Line: 7, Column: 11, Key: "internal/use/consumer.go:dupTable"},
		{Call: "check", Name: "violation", File: "lycaon/internal/use/consumer.go", Line: 8, Column: 14, Key: "internal/use/consumer.go:dupTable"},
	})
}
