package progress

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// objectiveSchemaEnums reads the artifact and predicate kinds update_progress
// offers the model.
func objectiveSchemaEnums(t *testing.T) (artifacts, predicates []string) {
	t.Helper()
	raw, err := config.Read(config.ToolSchemasDir.Join("update_progress.yaml"))
	testutil.FailErr(t, "read update_progress schema", err)
	type subject struct {
		Properties struct {
			Kind struct {
				Enum []string `yaml:"enum"`
			} `yaml:"kind"`
		} `yaml:"properties"`
	}
	var doc struct {
		Schema struct {
			Properties struct {
				Objective struct {
					Properties struct {
						Artifact  subject `yaml:"artifact"`
						Predicate subject `yaml:"predicate"`
					} `yaml:"properties"`
				} `yaml:"objective"`
			} `yaml:"properties"`
		} `yaml:"schema"`
	}
	testutil.FailErr(t, "decode update_progress schema", yaml.Unmarshal(raw, &doc))
	o := doc.Schema.Properties.Objective.Properties
	return o.Artifact.Properties.Kind.Enum, o.Predicate.Properties.Kind.Enum
}

// The tool offers exactly the kinds the host declares how to decide.
func TestObjectiveSchemaOffersDeclaredKinds(t *testing.T) {
	artifacts, predicates := objectiveSchemaEnums(t)
	if len(artifacts) == 0 || len(predicates) == 0 || len(AllVerificationArtifactKindValues()) == 0 || len(verificationPredicates) == 0 {
		t.Fatal("schema and host must offer artifact and predicate kinds")
	}
	var declaredArtifacts, declaredPredicates []string
	for _, kind := range AllVerificationArtifactKindValues() {
		declaredArtifacts = append(declaredArtifacts, string(kind))
	}
	for kind := range verificationPredicates {
		declaredPredicates = append(declaredPredicates, string(kind))
	}
	slices.Sort(artifacts)
	slices.Sort(predicates)
	slices.Sort(declaredArtifacts)
	slices.Sort(declaredPredicates)
	if !slices.Equal(artifacts, declaredArtifacts) {
		t.Errorf("schema artifact kinds %v, declared %v", artifacts, declaredArtifacts)
	}
	if !slices.Equal(predicates, declaredPredicates) {
		t.Errorf("schema predicate kinds %v, declared %v", predicates, declaredPredicates)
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
