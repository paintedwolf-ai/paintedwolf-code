package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

type inputPair struct {
	name    string
	files   map[string]string
	input   string
	valid   string
	invalid string
	sites   []invariants.Finding
}

func checkInputs(t *testing.T, family invariants.Family, pairs []inputPair) {
	t.Helper()
	for _, pair := range pairs {
		t.Run(pair.name, func(t *testing.T) {
			rule := invariantstest.Bare(invariantstest.Rule(t, family, pair.name))
			for _, tc := range []struct {
				body string
				want invariantstest.Outcome
			}{{pair.invalid, invariantstest.Violates}, {pair.valid, invariantstest.Passes}} {
				files := invariantstest.With(pair.files, map[string]string{pair.input: tc.body})
				c := invariantstest.Fixture(t, files)
				res := invariants.Evaluate(c, rule)
				invariantstest.Expect(t, res, tc.want, len(pair.sites))
				if tc.want == invariantstest.Violates {
					invariantstest.ExpectSites(t, res.Violations, pair.sites)
				}
			}
		})
	}
}
