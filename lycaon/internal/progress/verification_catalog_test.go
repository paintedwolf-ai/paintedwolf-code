package progress

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Every kind of check that a plan row can name is one the host can decide.
func TestEveryCheckKindIsDecided(t *testing.T) {
	kinds := AllVerificationPredicateKindValues()
	if len(kinds) != len(verificationPredicates) {
		t.Errorf("rows name %v, the host decides %d kinds", kinds, len(verificationPredicates))
	}
	for _, kind := range kinds {
		if _, decided := verificationPredicates[kind]; !decided {
			t.Errorf("nothing decides %s", kind)
		}
	}
}

// For every declared predicate × every observation method, only the declared
// method with a measurement decides the objective.
func TestOnlyTheDeclaredMethodDecidesEachPredicate(t *testing.T) {
	if len(verificationPredicates) == 0 {
		t.Fatal("no registered verification predicates")
	}
	wantMethod := map[VerificationPredicateKind]VerificationMethod{
		VerificationPredicatePageCount:  VerificationMethodStructuralPDF,
		VerificationPredicateTransition: VerificationMethodBrowserTransition,
		VerificationPredicateSuite:      VerificationMethodTestSuite,
		VerificationPredicateExitStatus: VerificationMethodChildExit,
	}
	if len(wantMethod) != len(verificationPredicates) {
		t.Fatalf("registered predicates = %d, expected table = %d", len(verificationPredicates), len(wantMethod))
	}
	nondeciding := []VerificationMethod{VerificationMethodManualInspection, "undeclared"}
	methods := slices.Clone(nondeciding)
	for kind, rule := range verificationPredicates {
		expected, ok := wantMethod[kind]
		if !ok {
			t.Fatalf("unexpected registered predicate %q", kind)
		}
		if rule.method != expected {
			t.Fatalf("predicate %q registered method %q, want %q", kind, rule.method, expected)
		}
		if rule.method == "" || rule.unmeasured == "" || rule.measured == nil || slices.Contains(nondeciding, rule.method) {
			t.Fatalf("predicate %q lacks a deciding adapter or measurement contract", kind)
		}
		if !slices.Contains(methods, expected) {
			methods = append(methods, expected)
		}
	}
	for kind, predicate := range verificationPredicates {
		expectedMethod := wantMethod[kind]
		o := VerificationObjective{SessionID: "session", TurnID: "turn", ItemID: "p1",
			Artifact:  VerificationArtifact{Kind: VerificationArtifactSourceTree, Identity: "root", Version: "rev"},
			Predicate: VerificationPredicate{Kind: kind, Selector: "check", Expected: "0"}}
		if predicate.pageRange {
			o.Artifact.Kind = predicate.artifact
			o.Predicate = VerificationPredicate{Kind: kind, Minimum: 1, Maximum: 3}
		}
		if kind == VerificationPredicateTransition {
			o.Artifact.Kind = VerificationArtifactDeployment
			o.Predicate.Expected = "won"
		}
		if kind == VerificationPredicateExitStatus {
			o.Predicate.Expected = "1"
		}
		if kind == VerificationPredicateSuite {
			o.Predicate.Expected = "pass"
		}
		if err := o.Validate(); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		for _, method := range methods {
			observed := VerificationObservation{ReceiptID: "r", Objective: o, Method: method, Selector: o.Predicate.Selector,
				Executed: true, Count: 2, Observed: o.Predicate.Expected}
			if method == VerificationMethodChildExit && expectedMethod != VerificationMethodChildExit {
				observed.Observed = "0"
			}
			got := o.Evaluate(o.Artifact, observed).Status
			want := api.VerificationDecisionUnverified
			if method == expectedMethod {
				want = api.VerificationDecisionVerified
			}
			if got != want {
				t.Errorf("%s observed by %s: %s, want %s", kind, method, got, want)
			}
			if method == expectedMethod {
				checkReceiptScopeAndContradictions(t, o, observed)
				observed.Count, observed.Observed = 0, ""
				if d := o.Evaluate(o.Artifact, observed); d.Status != api.VerificationDecisionUnverified || d.Reason != predicate.unmeasured {
					t.Errorf("%s without a measurement: %+v", kind, d)
				}
			}
		}
	}
	unknown := VerificationObjective{SessionID: "s", TurnID: "t", ItemID: "p1",
		Artifact: VerificationArtifact{Kind: VerificationArtifactFile, Identity: "a", Version: "v"}, Predicate: VerificationPredicate{Kind: "undeclared", Selector: "x", Expected: "y"}}
	if unknown.Validate() == nil {
		t.Error("an undeclared predicate kind must be refused")
	}
	unknown.Predicate.Kind, unknown.Artifact.Kind = VerificationPredicateTransition, "undeclared"
	if unknown.Validate() == nil {
		t.Error("an undeclared artifact kind must be refused")
	}
}
