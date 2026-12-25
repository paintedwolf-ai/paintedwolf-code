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
		{name: "a fact the policy does not take", cause: `const CauseNew KeepCause = "new"`, fact: `privategit.CauseNew: "git_new",`, want: invariantstest.Violates},
		// The policy takes this fact and has an example for it, but its cause says nothing about it.
		{name: "a fact without words", cause: `const CauseNew KeepCause = "new"`, fact: `privategit.CauseNew: "git_files_not_taken_over",`, want: invariantstest.Violates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/layeredfs/privategit/causes.go": `package privategit

type KeepCause string

const CauseStoreFailed KeepCause = "store_failed"
` + tc.cause + `

type EntryKind string

const EntriesRefs EntryKind = "refs"
`,
				"lycaon/internal/tools/native/gitcmd/owners.go": `package gitcmd

import "github.com/lycaon/lycaon/internal/layeredfs/privategit"

var keepCauseFacts = map[privategit.KeepCause]string{
	privategit.CauseStoreFailed: "git_store_failed",
	` + tc.fact + `
}

var tooManyFacts = map[privategit.EntryKind]string{privategit.EntriesRefs: "git_too_many_refs"}
`,
			})
			invariantstest.Expect(t, invariants.Evaluate(corpus, rule), tc.want, 0)
		})
	}
}
