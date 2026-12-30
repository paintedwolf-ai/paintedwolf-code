package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestObjectsNotKeptRuleFindsACauseThatIsNotTold(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, enumclosure.Family, "every-cause-of-objects-not-kept-is-told")
	for _, tc := range []struct {
		name, cause, fact string
		want              invariantstest.Outcome
	}{
		{name: "every cause told", want: invariantstest.Passes},
		{name: "no fact", cause: `const CauseNew KeepCause = "new"`, want: invariantstest.Violates},
		{name: "a fact the policy does not take", cause: `const CauseNew KeepCause = "new"`, fact: `case privategit.CauseNew: facts["git_new"] = true`, want: invariantstest.Violates},
		// The policy takes this fact and has an example for it, but its cause says nothing about it.
		{name: "a fact without words", cause: `const CauseNew KeepCause = "new"`, fact: `case privategit.CauseNew: facts["git_command_succeeded"] = true`, want: invariantstest.Violates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/config/packs/painted-wolf/platform/policy/GIT_OBJECTS_NOT_KEPT.yaml": `requires_facts: [paintedwolf.git_too_many_refs, paintedwolf.git_store_failed, paintedwolf.git_command_succeeded]
cause: '{% if paintedwolf.git_too_many_refs %}refs{% endif %}{% if paintedwolf.git_store_failed %}store{% endif %}'
scenarios:
  - vars: {git_too_many_refs: true}
  - vars: {git_store_failed: true}
  - vars: {git_command_succeeded: true}
`,
				"lycaon/internal/layeredfs/privategit/causes.go": `package privategit

type KeepCause string

const CauseStoreFailed KeepCause = "store_failed"
` + tc.cause + `

type EntryKind string

const EntriesRefs EntryKind = "refs"
`,
				"lycaon/internal/tools/native/gitcmd/owners.go": `package gitcmd

import "github.com/lycaon/lycaon/internal/layeredfs/privategit"

type Prepared struct{}

func (Prepared) keepFacts(cause privategit.KeepCause, kind privategit.EntryKind) map[string]any {
	facts := map[string]any{}
	switch kind {
	case privategit.EntriesRefs:
		facts["git_too_many_refs"] = true
	}
	switch cause {
	case privategit.CauseStoreFailed:
		facts["git_store_failed"] = true
	` + tc.fact + `
	}
	return facts
}
`,
			})
			result := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, result, tc.want, 0)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/layeredfs/privategit/causes.go", 6, 7, invariants.ID{Call: "check", Finding: "violation", Key: "CauseNew"})
			}
		})
	}
}
