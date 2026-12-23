package definition

import (
	"testing"

	sessionposture "github.com/lycaon/lycaon/internal/session/posture"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPhaseRequiresAgentReadsPostureCatalog(t *testing.T) {
	entries, err := sessionposture.LoadCatalog()
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	for _, p := range api.AllSessionPostureValues() {
		manifest := FinalizeManifest(Manifest{
			ID:      "ask-posture-check",
			Version: "1.0.0",
			PhaseDefs: []PhaseDef{{
				ID:           "stage",
				CompleteWhen: "gates_satisfied",
				OnEnter:      PhaseOnEnter{SetPosture: string(p)},
			}},
		})
		got := manifest.PhaseRequiresAgent("stage")
		want := entries[p].RequiresAgent
		if got != want {
			t.Errorf("PhaseRequiresAgent(SetPosture=%q) = %v, want %v", p, got, want)
		}
	}
	unknown := FinalizeManifest(Manifest{
		ID:      "ask-posture-unknown",
		Version: "1.0.0",
		PhaseDefs: []PhaseDef{{
			ID:           "stage",
			CompleteWhen: "gates_satisfied",
			OnEnter:      PhaseOnEnter{SetPosture: "undeclared"},
		}},
	})
	if !unknown.PhaseRequiresAgent("stage") {
		t.Error("unknown SetPosture must fail closed to RequiresAgent=true")
	}
}
