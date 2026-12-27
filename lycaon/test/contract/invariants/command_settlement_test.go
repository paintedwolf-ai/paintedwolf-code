package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestCommandSettlementBoundaries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		rule, path, source, boundary, bypass string
		violations                           int
	}{
		{
			rule: "command-redirects-publish-through-settlement",
			path: "lycaon/internal/commandprogram/evaluate_redirect.go",
			source: `package commandprogram
import "context"
type OutputPublished struct{}
type StagedOutput interface {
	Publish(context.Context) (OutputPublished, error)
	Abandon(context.Context) error
}
type stagedRedirect struct{}
func (stagedRedirect) finish(out StagedOutput) {
	out.Publish(context.Background())
}
type unrelated struct{}
func (unrelated) Publish() {}
func valid() { unrelated{}.Publish() }
`,
			boundary: "finish",
			bypass: `
func direct(out StagedOutput) { out.Publish(context.Background()) }
func detached(out interface{ Publish(context.Context) (OutputPublished, error) }) {
	_ = out.Publish
}
func expression() { _ = StagedOutput.Publish }
`,
			violations: 3,
		},
		{
			rule: "command-child-receipts-settle-through-dispatcher",
			path: "lycaon/internal/tools/native/command/program_dispatch.go",
			source: `package command
import (
	"context"
	store "github.com/lycaon/lycaon/internal/invocation"
)
type ProgramDispatcher struct{}
func (ProgramDispatcher) settleWith(r *store.SQLRecorder) {
	r.SettleChild(context.Background(), "", store.Settlement{})
}
type unrelated struct{}
func (unrelated) SettleChild(string) {}
func valid() { unrelated{}.SettleChild("") }
`,
			boundary: "settleWith",
			bypass: `
func direct(r *store.SQLRecorder) { r.SettleChild(context.Background(), "", store.Settlement{}) }
func detached(r interface{ SettleChild(context.Context, string, store.Settlement) error }) {
	_ = r.SettleChild
}
func expression() { _ = (*store.SQLRecorder).SettleChild }
`,
			violations: 3,
		},
	}
	const recorder = `package invocation
import "context"
type SQLRecorder struct{}
type Settlement struct{}
func (*SQLRecorder) SettleChild(context.Context, string, Settlement) error { return nil }
`
	for _, tt := range tests {
		t.Run(tt.rule, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Rule(t, forbiddencalls.Family, tt.rule)
			for _, control := range []struct {
				name, source string
				want         invariantstest.Outcome
				violations   int
			}{
				{"permitted boundary and unrelated method", tt.source, invariantstest.Passes, 0},
				{"direct and indirect bypasses", tt.source + tt.bypass, invariantstest.Violates, tt.violations},
			} {
				t.Run(control.name, func(t *testing.T) {
					files := map[string]string{
						tt.path:                               control.source,
						"lycaon/internal/invocation/store.go": recorder,
					}
					result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
					invariantstest.Expect(t, result, control.want, control.violations)
					if control.want == invariantstest.Violates {
						file := strings.TrimPrefix(tt.path, "lycaon/")
						invariantstest.ExpectSite(t, result.Violations, file, strings.Count(tt.source, "\n")+2, file+":direct")
					}
				})
			}
		})
	}
}

func TestCommandPublicationDecision(t *testing.T) {
	t.Parallel()
	const contract = `package toolcontract
type ProducerResult struct{ PublicationEligible bool }
type ProgramChildSettlement struct{ OutputPublishable bool; HostStopCode string }
`
	const source = `package commandprogram
import tc "github.com/lycaon/lycaon/internal/toolcontract"
type CallOutcome struct{ Producer tc.ProducerResult; Stop string }
func (c CallOutcome) Settlement() tc.ProgramChildSettlement {
	return tc.ProgramChildSettlement{OutputPublishable: c.Stop == "" && c.Producer.PublicationEligible, HostStopCode: c.Stop}
}
type frame struct{}
type other struct{ PublicationEligible bool }
func (frame) settle(c CallOutcome, x other) bool { return x.PublicationEligible }
`
	const file = "internal/commandprogram/call_outcome.go"
	rule := invariantstest.Rule(t, forbiddencalls.Family, "command-publication-includes-host-decision")
	for _, test := range []struct {
		decision string
		want     invariantstest.Outcome
		count    int
	}{
		{"return x.PublicationEligible", invariantstest.Passes, 0},
		{"p := c.Producer; return p.PublicationEligible", invariantstest.Violates, 1},
		{"var s tc.ProgramChildSettlement; s.OutputPublishable = true; return false", invariantstest.Violates, 1},
		{"_ = tc.ProgramChildSettlement{HostStopCode: c.Stop}; return true", invariantstest.Violates, 1},
	} {
		result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			"lycaon/" + file:                                  strings.Replace(source, "return x.PublicationEligible", test.decision, 1),
			"lycaon/internal/toolcontract/receipt.go":         contract,
			"lycaon/internal/tools/native/command/receipt.go": `package command
import tc "github.com/lycaon/lycaon/internal/toolcontract"
func record(r tc.ProgramChildSettlement) bool { return r.Result.PublicationEligible }`,
		}), rule)
		invariantstest.Expect(t, result, test.want, test.count)
		if test.count != 0 {
			invariantstest.ExpectSite(t, result.Violations, file, 9, file+":frame.settle")
		}
	}
}
