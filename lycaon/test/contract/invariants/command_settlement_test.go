package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
						col := result.Violations[0].Column
						if col <= 0 {
							t.Fatalf("expected non-zero column for %s", file)
						}
						invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, strings.Count(tt.source, "\n")+2, col, invariants.ID{Call: "check", Finding: "violation", Key: file + ":direct"})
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
func (c CallOutcome) OutputPublishable() bool { return c.Stop == "" && c.Producer.PublicationEligible }
func (c CallOutcome) Settlement() tc.ProgramChildSettlement {
	return tc.ProgramChildSettlement{OutputPublishable: c.OutputPublishable(), HostStopCode: c.Stop}
}
type frame struct{}
type other struct{ PublicationEligible bool }
func helper(c CallOutcome) bool { return c.Producer.PublicationEligible }
func (frame) settle(c CallOutcome, x other) bool { return c.OutputPublishable() }
`
	const file = "internal/commandprogram/call_outcome.go"
	rule := invariantstest.Rule(t, forbiddencalls.Family, "command-publication-includes-host-decision")
	for _, test := range []struct {
		name     string
		decision string
		// at starts at the reported name, inside fn. Empty means no violation.
		at, fn string
	}{
		{"uses checked OutputPublishable", "return c.OutputPublishable()", "", ""},
		{"ignores OutputPublishable with unrelated field", "return x.PublicationEligible", "settle(c", "frame.settle"},
		{"reads Producer.PublicationEligible directly", "p := c.Producer; return p.PublicationEligible && c.OutputPublishable()", "PublicationEligible &&", "frame.settle"},
		{"reads Producer.PublicationEligible via helper", "return helper(c) && c.OutputPublishable()", "PublicationEligible }\nfunc (frame)", "helper"},
		{"sets OutputPublishable outside Settlement", "var s tc.ProgramChildSettlement; s.OutputPublishable = true; return c.OutputPublishable()", "OutputPublishable = true", "frame.settle"},
		{"constructs HostStopCode outside Settlement", "_ = tc.ProgramChildSettlement{HostStopCode: c.Stop}; return c.OutputPublishable()", "HostStopCode: c.Stop};", "frame.settle"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			text := strings.Replace(source, "return c.OutputPublishable() }\n", test.decision+" }\n", 1)
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/" + file: text,
				"lycaon/internal/toolcontract/receipt.go": contract,
				"lycaon/internal/tools/native/command/receipt.go": `package command
import tc "github.com/lycaon/lycaon/internal/toolcontract"
func record(r tc.ProgramChildSettlement) tc.ProgramChildSettlement { return r }`,
			}), rule)
			if test.at == "" {
				invariantstest.Expect(t, result, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			before, _, found := strings.Cut(text, test.at)
			if !found {
				t.Fatalf("the fixture has no %q", test.at)
			}
			line, column := strings.Count(before, "\n")+1, len(before)-strings.LastIndex(before, "\n")
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, line, column, invariants.ID{Call: "check", Finding: "violation", Key: file + ":" + test.fn})
		})
	}
}

type stubPolicyRefusal struct{ code policycode.Code }

func (e stubPolicyRefusal) Error() string               { return e.code.String() }
func (e stubPolicyRefusal) PolicyCode() policycode.Code { return e.code }

func TestCallOutcomeSettlementPreservesIndependentFacts(t *testing.T) {
	t.Parallel()
	eligibleProducer := toolcontract.ProducerResult{
		Status:              0,
		Terminal:            toolcontract.ProducerCompleted,
		Complete:            true,
		PublicationEligible: true,
		EffectCertainty:     toolcontract.EffectNone,
	}
	ineligibleProducer := toolcontract.ProducerResult{
		Status:              1,
		Terminal:            toolcontract.ProducerCompleted,
		Complete:            true,
		PublicationEligible: false,
		EffectCertainty:     toolcontract.EffectNone,
	}

	t.Run("eligible success", func(t *testing.T) {
		t.Parallel()
		got := commandprogram.CallOutcome{Producer: eligibleProducer}.Settlement(true)
		if !got.OutputPublishable || got.HostStopCode != "" || !got.Result.PublicationEligible || !got.OwnerInvoked {
			t.Fatalf("eligible settlement = %+v, want OutputPublishable=true HostStopCode='' Result.PublicationEligible=true", got)
		}
	})

	t.Run("host stop overrides publication while preserving producer eligibility", func(t *testing.T) {
		t.Parallel()
		got := commandprogram.CallOutcome{
			Producer: eligibleProducer,
			HostStop: policycode.CommandLimitExceeded,
		}.Settlement(true)
		if got.OutputPublishable || got.HostStopCode != policycode.CommandLimitExceeded.String() || !got.Result.PublicationEligible {
			t.Fatalf("host-stopped settlement = %+v, want OutputPublishable=false HostStopCode=%q Result.PublicationEligible=true", got, policycode.CommandLimitExceeded)
		}
	})

	t.Run("ineligible producer", func(t *testing.T) {
		t.Parallel()
		got := commandprogram.CallOutcome{Producer: ineligibleProducer}.Settlement(true)
		if got.OutputPublishable || got.HostStopCode != "" || got.Result.PublicationEligible {
			t.Fatalf("ineligible settlement = %+v, want OutputPublishable=false HostStopCode='' Result.PublicationEligible=false", got)
		}
	})

	t.Run("typed refusal via Checked stops publication", func(t *testing.T) {
		t.Parallel()
		got := commandprogram.CallOutcome{Producer: eligibleProducer}.Checked(stubPolicyRefusal{code: policycode.CommandLimitExceeded}).Settlement(true)
		if got.OutputPublishable || got.HostStopCode != policycode.CommandLimitExceeded.String() || !got.Result.PublicationEligible {
			t.Fatalf("checked refusal settlement = %+v, want OutputPublishable=false HostStopCode=%q Result.PublicationEligible=true", got, policycode.CommandLimitExceeded)
		}
	})

	t.Run("missing result via Checked stops publication", func(t *testing.T) {
		t.Parallel()
		got := commandprogram.CallOutcome{Producer: eligibleProducer}.Checked(&commandprogram.ResultNotRecorded{}).Settlement(true)
		if got.OutputPublishable || got.HostStopCode != "" || !got.Result.PublicationEligible {
			t.Fatalf("missing result settlement = %+v, want OutputPublishable=false HostStopCode='' Result.PublicationEligible=true", got)
		}
	})
}

func TestCommandAbandonmentRetainsSettlementErrors(t *testing.T) {
	t.Parallel()
	const staged = `package commandprogram
import "context"
type StagedOutput interface {
	Publish(context.Context) error
	Abandon(context.Context) error
}
`
	const source = `package tools
import (
	"context"
	"errors"
	cp "github.com/lycaon/lycaon/internal/commandprogram"
)
type CommandOutputWrite struct { Abandon func(context.Context, error) error }
type wrapped struct{ CommandOutputWrite }
type other struct{}
func (other) Abandon(context.Context) error { return nil }
func settle(ctx context.Context, out cp.StagedOutput, w wrapped) error {
	other{}.Abandon(ctx)
	return errors.Join(out.Abandon(ctx), w.Abandon(ctx, nil))
}
`
	const file = "internal/tools/output.go"
	const stagedPath = "lycaon/internal/commandprogram/output.go"
	rule := invariantstest.Rule(t, forbiddencalls.Family, "command-abandon-errors-are-retained")
	for _, statement := range []string{"", "out.Abandon(ctx)", "_ = w.Abandon(ctx, nil)", "defer out.Abandon(ctx)", "go w.Abandon(ctx, nil)", "var _ = out.Abandon(ctx)"} {
		t.Run("discard "+statement, func(t *testing.T) {
			t.Parallel()
			body := source + "func drop(ctx context.Context, out cp.StagedOutput, w wrapped) { " + statement + " }"
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/" + file: body,
				stagedPath:       staged,
			}), rule)
			if statement == "" {
				invariantstest.Expect(t, result, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			col := result.Violations[0].Column
			if col <= 0 {
				t.Fatalf("expected non-zero column for %s", file)
			}
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, strings.Count(source, "\n")+1, col, invariants.ID{Call: "check", Finding: "violation", Key: file + ":drop"})
		})
	}
}

func TestRecoverySlotProof(t *testing.T) {
	t.Parallel()
	const dir = "internal/projectsource/"
	const file = dir + "source_history_retention.go"
	const source = `package projectsource
import fs "github.com/lycaon/lycaon/internal/fseffect"
type retiredSlot struct{ id string }
type alias = retiredSlot
type unrelated struct{ id string }
func recoverySlot() *retiredSlot { return &retiredSlot{} }
func (slot *retiredSlot) remove() { fs.RemoveTreeGuarded(slot.id) }
func normal() { recoverySlot().remove(); _ = unrelated{} }
`
	for _, tc := range []struct{ rule, bypass string }{
		{"retired-slot-requires-journal-proof", "func bypass() { _ = &alias{} }"},
		{"retired-slot-requires-journal-proof", "func bypass() { _ = new(alias) }"},
		{"retired-slot-requires-journal-proof", "func bypass() { var slot alias; slot.remove() }"},
		{"retired-slot-requires-journal-proof", "func bypass() { _ = alias(unrelated{}) }"},
		{"project-source-removal-requires-reviewed-entry", "func bypass() { drop := fs.RemoveTreeGuarded; drop(\"slot\") }"},
		{"project-source-removal-requires-reviewed-entry", "func bypass() { fs.TreeRemoval{}.Remove(\"slot\") }"},
	} {
		t.Run(tc.bypass, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Rule(t, forbiddencalls.Family, tc.rule)
			files := map[string]string{
				"lycaon/" + file: source,
				"lycaon/internal/fseffect/remove.go": `package fseffect
type TreeRemoval struct{}
func Remove(string) {}
func (TreeRemoval) Remove(string) {}
func RemoveTreeGuarded(string) {}
`,
				"lycaon/" + dir + "source_copy.go": `package projectsource
import (
	"os"
	fs "github.com/lycaon/lycaon/internal/fseffect"
)
type SourceEffects struct{}
func clearSourceStage() { fs.RemoveTreeGuarded("stage") }
func (SourceEffects) removeSourceStage() { _ = os.Remove("stage") }
`,
				"lycaon/" + dir + "source_move.go": `package projectsource
import fs "github.com/lycaon/lycaon/internal/fseffect"
func (SourceEffects) publishSourceMove() { fs.RemoveTreeGuarded("move") }
`,
				"lycaon/" + dir + "source_trash.go": `package projectsource
import fs "github.com/lycaon/lycaon/internal/fseffect"
func (SourceEffects) disposeSourceEntry() { fs.RemoveTreeGuarded("entry") }
`,
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
			files["lycaon/"+file] += tc.bypass + "\n"
			got := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, got, invariantstest.Violates, 1)
			col := got.Violations[0].Column
			if col <= 0 {
				t.Fatalf("expected non-zero column for %s", file)
			}
			invariantstest.ExpectSite(t, got.Violations, "lycaon/"+file, strings.Count(source, "\n")+1, col, invariants.ID{Call: "check", Finding: "violation", Key: file + ":bypass"})
		})
	}
}
