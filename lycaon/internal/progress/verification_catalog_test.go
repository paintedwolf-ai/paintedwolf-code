package progress

import (
	"os"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/testutil"
)

// objectiveSchemaEnums reads the artifact and predicate kinds update_progress
// offers the model.
func objectiveSchemaEnums(t *testing.T) (artifacts, predicates []string) {
	t.Helper()
	raw, err := os.ReadFile("../../config/packs/painted-wolf/platform/tools/schemas/update_progress.yaml")
	testutil.FailErr(t, "read file", err)
	var doc struct {
		Schema struct {
			Properties struct {
				Objective struct {
					Properties struct {
						Artifact struct {
							Properties struct {
								Kind struct {
									Enum []string `yaml:"enum"`
								} `yaml:"kind"`
							} `yaml:"properties"`
						} `yaml:"artifact"`
						Predicate struct {
							Properties struct {
								Kind struct {
									Enum []string `yaml:"enum"`
								} `yaml:"kind"`
							} `yaml:"properties"`
						} `yaml:"predicate"`
					} `yaml:"properties"`
				} `yaml:"objective"`
			} `yaml:"properties"`
		} `yaml:"schema"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		testutil.FailErr(t, "unmarshal YAML document", err)
	}
	o := doc.Schema.Properties.Objective.Properties
	return o.Artifact.Properties.Kind.Enum, o.Predicate.Properties.Kind.Enum
}

// The tool offers exactly the kinds the host declares how to decide.
func TestObjectiveSchemaOffersDeclaredKinds(t *testing.T) {
	artifacts, predicates := objectiveSchemaEnums(t)
	var declaredArtifacts, declaredPredicates []string
	for _, kind := range verificationArtifactKinds {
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
	methods := []VerificationMethod{
		VerificationMethodManualInspection, VerificationMethodStructuralPDF, VerificationMethodBrowserTransition,
		VerificationMethodTestSuite, VerificationMethodChildExit,
	}
	for kind, predicate := range verificationPredicates {
		o := VerificationObjective{SessionID: "session", TurnID: "turn", ItemID: "p1",
			Artifact:  VerificationArtifact{Kind: VerificationArtifactSourceTree, Identity: "root", Version: "rev"},
			Predicate: VerificationPredicate{Kind: kind, Selector: "check", Expected: "0"}}
		if predicate.pageRange {
			o.Artifact.Kind = predicate.artifact
			o.Predicate = VerificationPredicate{Kind: kind, Minimum: 1, Maximum: 3}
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
			if method == VerificationMethodChildExit && predicate.method != VerificationMethodChildExit {
				observed.Observed = "0"
			}
			got := string(o.Evaluate(o.Artifact, observed).Status)
			want := "unverified"
			if method == predicate.method {
				want = "verified"
			}
			if got != want {
				t.Errorf("%s observed by %s: %s, want %s", kind, method, got, want)
			}
			observed.Count, observed.Observed = 0, ""
			if method == predicate.method {
				if d := o.Evaluate(o.Artifact, observed); string(d.Status) != "unverified" || d.Reason != predicate.unmeasured {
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
