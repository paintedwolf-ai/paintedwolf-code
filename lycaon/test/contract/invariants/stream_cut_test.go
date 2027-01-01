package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestStreamScreeningSaysWhetherItWasCut(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Bare(invariantstest.Rule(t, failclosed.Family, "stream-screening-says-whether-it-was-cut"))
	for name, tc := range map[string]struct {
		options string
		want    invariantstest.Outcome
	}{
		"stated":                {"captureprojection.StreamOptions{Policy: secretmatch.StreamPolicy{ManagedEchoes: true, Cut: cut}}", invariantstest.Passes},
		"without keys":          {"captureprojection.StreamOptions{secretmatch.StreamPolicy{true, cut}}", invariantstest.Passes},
		"policy leaves it open": {"captureprojection.StreamOptions{Policy: secretmatch.StreamPolicy{ManagedEchoes: true}}", invariantstest.Violates},
		"options leave it open": {"captureprojection.StreamOptions{}", invariantstest.Violates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/secretmatch/stream.go": "package secretmatch\ntype StreamPolicy struct{ ManagedEchoes, Cut bool }\nvar Whole = StreamPolicy{Cut: false}\n",
				"lycaon/internal/captureprojection/stream.go": `package captureprojection
import "github.com/lycaon/lycaon/internal/secretmatch"
type StreamOptions struct{ Policy secretmatch.StreamPolicy }
var Whole = StreamOptions{Policy: secretmatch.Whole}
`,
				"lycaon/internal/capture/keep.go": `package capture
import (
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/secretmatch"
)
var _ secretmatch.StreamPolicy
func keep(cut bool) any { return ` + tc.options + ` }
`,
			}), rule)
			invariantstest.Expect(t, res, tc.want, 1)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/capture/keep.go", 7, res.Violations[0].Column,
					invariants.ID{Call: "check", Finding: "violation", Key: "internal/capture/keep.go:keep"})
			}
		})
	}
}
