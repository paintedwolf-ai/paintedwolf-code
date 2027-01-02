package review

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(promptstest.WithRecords(prompts.HostFacts{
		SessionMode: string(api.SessionModeAgent),
		Profiles:    profiles,
		RootCount:   1,
	}), prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
	testutil.FailErr(t, "create coordinator reader", err)
	for _, tc := range []struct {
		code                       policycode.Code
		verdict, cited, path, want string
	}{
		{policycode.SubmitVerdictInventoryUnaccounted, `{"verdict":"SELECTED"}`, `[]`, `$.set_asides[0].scanner`, "SCANNER"},
		{policycode.SubmitVerdictInventoryUnaccounted, `{"set_asides":[{"reason":"kept"}]}`, `[]`, `$.set_asides[1].scanner`, "SCANNER"},
		{policycode.SubmitVerdictCitationsRequired, `{"verdict":"APPROVED"}`, `[]`, `$[0].path`, "PATH"},
	} {
		ctx := curationctx.WithSession(toolreach.WithRequest(t.Context(), reader.Reach()), curationctx.Session{SessionID: t.Name()})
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

// Product-path invariant: every verdict refusal routed through RequestRefusedError
// and projectpaths.DatabaseStop — both directly and after JSON persistence/reload —
// retains its review details and never renders an empty reason or empty schema slot.
func TestRowRefusalsThroughDatabaseStopAndStorageNeverRenderEmptyReasons(t *testing.T) {
	_, _, plane := verdictPolicies(t)
	cases := []struct {
		code     policycode.Code
		details  map[string]any
		wantText []string
	}{
		{
			code: policycode.SubmitVerdictInvalid,
			details: map[string]any{
				"reason":        "claim c1 status hardening is not declared for this phase (want one of claimed)",
				"expected_call": "{claims: [{id, statement, status?: claimed}], verdict: CLAIMED}",
			},
			wantText: []string{
				"claim c1 status hardening is not declared for this phase (want one of claimed)",
				"{claims: [{id, statement, status?: claimed}], verdict: CLAIMED}",
			},
		},
		{
			code: policycode.SubmitVerdictIterationCap,
			details: map[string]any{
				"attempt": 4, "iteration_cap": 4, "terminal_value": "CLAIMED",
			},
			wantText: []string{"4", "CLAIMED"},
		},
		{
			code: policycode.SubmitVerdictReviewerMissing,
			details: map[string]any{
				"missing_reviewers": []string{"reviewer-1"},
			},
			wantText: []string{"reviewer-1"},
		},
		{
			code: policycode.SubmitVerdictReviewerUncited,
			details: map[string]any{
				"uncited_reviewers": []string{"reviewer-2"},
			},
			wantText: []string{"reviewer-2"},
		},
		{
			code: policycode.SubmitVerdictCitationUngrounded,
			details: map[string]any{
				"ungrounded_sample": []string{"missing#3"},
				"observed_handles":  []string{"observed#4"},
			},
			wantText: []string{"missing#3"},
		},
		{
			code: policycode.SubmitVerdictScanGroupUnknown,
			details: map[string]any{
				"unknown_groups": []string{"group:unknown-1"},
			},
			wantText: []string{"group:unknown-1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.code.String(), func(t *testing.T) {
			original := refuseVerdict(&api.WorkflowRun{CurrentPhase: "claims"}, tc.code, tc.details)
			reject := toolrejection.AsToolReject(original)
			if reject == nil {
				t.Fatalf("refuseVerdict returned non-ToolReject: %v", original)
			}
			rowErr := &recordrelations.RequestRefusedError{
				Relation: recordrelations.Verdicts, Position: 1,
				Code: reject.Code, Data: reject.Data, Review: reject.ReviewDetails,
			}
			raw, err := json.Marshal(rowErr)
			testutil.FailErr(t, "marshal stored refusal", err)
			var restored recordrelations.RequestRefusedError
			testutil.FailErr(t, "unmarshal stored refusal", json.Unmarshal(raw, &restored))

			for _, route := range []struct {
				name string
				err  *recordrelations.RequestRefusedError
			}{
				{"direct", rowErr},
				{"restored_after_restart", &restored},
			} {
				t.Run(route.name, func(t *testing.T) {
					stop := projectpaths.DatabaseStop(shell.Kind(route.err), route.err, shell.Result{Status: 1})
					ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: t.Name()})
					failure := plane.RejectObservation(ctx, "command", "coordinator", nil, stop)
					refusal, ok := guidance.RefusalFromError(failure)
					if !ok || refusal.Code() != tc.code {
						t.Fatalf("RejectObservation = %v, want code %s", failure, tc.code)
					}
					if !carriesRuleCopy(refusal.Copy) {
						t.Fatalf("empty rule copy: %+v", refusal.Copy)
					}
					cause := strings.TrimSpace(refusal.Copy["cause"])
					fix := strings.TrimSpace(refusal.Copy["fix"])
					if strings.HasPrefix(cause, ".") || strings.Contains(cause, ": .") || strings.Contains(fix, "takes .") {
						t.Fatalf("rendered empty fact slot in refusal: cause=%q fix=%q", cause, fix)
					}
					joined := refusal.Copy["what"] + "\n" + cause + "\n" + fix
					for _, want := range tc.wantText {
						if !strings.Contains(joined, want) {
							t.Errorf("rendered refusal lacks %q:\nwhat=%q\ncause=%q\nfix=%q", want, refusal.Copy["what"], cause, fix)
						}
					}
				})
			}
		})
	}
}
