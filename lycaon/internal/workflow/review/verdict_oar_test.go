package review

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkflowVerdictRefusalsRetainPolicyOccurrenceAndStructuredCause(t *testing.T) {
	rules, pipeline, plane := verdictPolicies(t)
	for _, code := range []string{
		policycode.SubmitVerdictInvalid.String(), policycode.SubmitVerdictUnavailable.String(), policycode.SubmitVerdictIterationCap.String(),
		policycode.SubmitVerdictReviewerMissing.String(), policycode.SubmitVerdictCitationsRequired.String(),
		policycode.SubmitVerdictCitationUngrounded.String(), policycode.SubmitVerdictReviewerUncited.String(),
	} {
		t.Run(code, func(t *testing.T) {
			rule, ok := rules.Get(code)
			if !ok {
				t.Fatalf("missing rule %s", code)
			}
			rule.OnFire = []oar.OnFireAction{oar.OnFireIncrementCounter}
			ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: t.Name()})
			details := map[string]any{
				"reason": "invalid {{ literal }} field", "expected_call": "current schema",
				"attempt": 4, "iteration_cap": 4, "terminal_value": "DECIDED",
				"missing_reviewers": []string{"reviewer-1"}, "uncited_reviewers": []string{"reviewer-2"},
				"ungrounded_sample": []string{"missing#3"}, "observed_handles": []string{"observed#4"},
			}
			original := refuseVerdict(&api.WorkflowRun{CurrentPhase: "review-phase"}, policycodetest.Resolve(t, code), details)
			reject := toolrejection.AsToolReject(original)
			if reject == nil || reject.Code.String() != code {
				t.Fatalf("verdict refusal: %v want %s", original, code)
			}
			failure := plane.RejectObservation(ctx, "command", "coordinator", nil, reject)
			refusal, ok := guidance.RefusalFromError(failure)
			if !ok || refusal.Code().String() != code || toolrejection.AsToolReject(failure) != reject || !carriesRuleCopy(refusal.Copy) {
				t.Fatalf("lost evaluated refusal or original cause: %v", failure)
			}
			if count := pipeline.Counters().Get(t.Name(), rule.Qualified(), oar.CounterFire); count != 1 {
				t.Fatalf("refusal fired %d times", count)
			}
			if code == policycode.SubmitVerdictInvalid.String() && !strings.Contains(refusal.Copy["cause"], "invalid {{ literal }} field") {
				t.Fatalf("host observation was lost or reinterpreted: %+v", refusal.Copy)
			}
			if reject.Data["phase"] != "review-phase" || reject.Data["expected_call"] != details["expected_call"] {
				t.Fatalf("lost the phase or its schema: %+v", reject.Data)
			}
		})
	}
}

func verdictPolicies(t *testing.T) (*oar.RuleSet, *oar.GuardPipeline, toolfeedback.BlockPlane) {
	t.Helper()
	root := testutil.CheckoutRoot(t)
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallFile(filepath.Join(root, "lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "create policy loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load workflow hints", err)
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	plane := toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(hints), nil)}
	return rules, pipeline, plane
}

// The statement that a refusal offers changes the open verdict also where the
// verdict has none of the lists it repairs.
func TestTheRepairARefusalOffersReachesAMissingList(t *testing.T) {
	_, _, plane := verdictPolicies(t)
	for _, tc := range []struct {
		code                       policycode.Code
		verdict, cited, path, want string
	}{
		{policycode.SubmitVerdictInventoryUnaccounted, `{"verdict":"SELECTED"}`, `[]`, `$.set_asides[0].scanner`, "SCANNER"},
		{policycode.SubmitVerdictInventoryUnaccounted, `{"set_asides":[{"reason":"kept"}]}`, `[]`, `$.set_asides[1].scanner`, "SCANNER"},
		{policycode.SubmitVerdictCitationsRequired, `{"verdict":"APPROVED"}`, `[]`, `$[0].path`, "PATH"},
	} {
		ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: t.Name()})
		reject := toolrejection.AsToolReject(refuseVerdict(&api.WorkflowRun{CurrentPhase: "review"}, tc.code, map[string]any{"reason": "1 of 1 groups"}))
		reject.Data["open_verdict"] = "open-1"
		refusal, ok := guidance.RefusalFromError(plane.RejectObservation(ctx, "command", "coordinator", nil, reject))
		if !ok {
			t.Fatalf("%s rendered no refusal", tc.code)
		}
		_, rest, _ := strings.Cut(refusal.Copy["fix"], "<<'SQL'\n")
		statement, _, found := strings.Cut(rest, "\nSQL")
		if !found {
			t.Fatalf("%s offers no statement: %q", tc.code, refusal.Copy["fix"])
		}
		database, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "records.db"))
		testutil.FailErr(t, "open database", err)
		t.Cleanup(func() { _ = database.Close() })
		_, err = database.ExecContext(ctx, "CREATE TABLE verdicts(id TEXT, verdict TEXT, cited_evidence TEXT)")
		testutil.FailErr(t, "create table", err)
		_, err = database.ExecContext(ctx, "INSERT INTO verdicts VALUES ('open-1', ?, ?)", tc.verdict, tc.cited)
		testutil.FailErr(t, "add verdict", err)
		_, err = database.ExecContext(ctx, statement)
		testutil.FailErr(t, "run the offered statement", err)
		column := "verdict"
		if tc.path[1] == '[' {
			column = "cited_evidence"
		}
		var got sql.NullString
		testutil.FailErr(t, "read verdict", database.QueryRowContext(ctx, "SELECT json_extract("+column+", ?) FROM verdicts", tc.path).Scan(&got))
		if got.String != tc.want {
			t.Errorf("%s left %s at %s = %q", tc.code, column, tc.path, got.String)
		}
	}
}

// carriesRuleCopy reports whether a decision kept the rule's evaluated copy:
// every shipped rule says what happened and why.
func carriesRuleCopy(copy map[string]string) bool {
	for _, member := range []string{"what", "cause"} {
		if copy[member] == "" {
			return false
		}
	}
	return true
}
