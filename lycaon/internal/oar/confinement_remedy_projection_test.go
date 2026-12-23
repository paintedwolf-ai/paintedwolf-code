package oar

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox/linuxsandboxtest"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// TestConfinementRemedyProjectionMatchesLinuxSandboxRemedies verifies
// bidirectional parity between linuxsandboxtest.Remedies() and the OAR profile's
// paintedwolf.confinement_remedy_* declarations, and proves ProjectActivation
// projects exact boolean values for matching and unrelated inputs.
func TestConfinementRemedyProjectionMatchesLinuxSandboxRemedies(t *testing.T) {
	t.Parallel()
	remedies := linuxsandboxtest.Remedies()
	if len(remedies) == 0 {
		t.Fatal("linuxsandboxtest.Remedies() returned empty")
	}

	env, err := InstalledEngineDeclaration().Environment()
	if err != nil {
		t.Fatalf("InstalledEngineDeclaration().Environment(): %v", err)
	}
	expected := make(map[string]bool, len(remedies))
	for _, remedy := range remedies {
		factName := "paintedwolf.confinement_remedy_" + string(remedy)
		expected[factName] = true
		decl, ok := env.Facts[factName]
		if !ok {
			t.Errorf("linuxsandbox remedy %q missing OAR profile declaration %s", remedy, factName)
			continue
		}
		if decl.Type != oarcore.TypeBool {
			t.Errorf("%s declared as %s, want bool", factName, decl.Type)
		}
	}
	for name := range env.Facts {
		if strings.HasPrefix(name, "paintedwolf.confinement_remedy_") && !expected[name] {
			t.Errorf("OAR profile declares %s with no matching linuxsandboxtest.Remedies() entry", name)
		}
	}

	for _, target := range remedies {
		key := "confinement_remedy_" + string(target)
		gc := NewGuardContext()
		gc.Anchor = AnchorToolRejected
		gc.ObservationData = map[string]any{key: true}
		act, err := ProjectActivation(gc)
		if err != nil {
			t.Fatalf("ProjectActivation(%s): %v", key, err)
		}
		for _, other := range remedies {
			factName := "paintedwolf.confinement_remedy_" + string(other)
			raw, present := act[factName]
			if other == target {
				got, ok := raw.(bool)
				if !present || !ok || !got {
					t.Errorf("matching %s: got %#v (present=%v), want true", factName, raw, present)
				}
			} else if present {
				if got, ok := raw.(bool); !ok || got {
					t.Errorf("unrelated %s when %s=true: got %#v, want false or absent", factName, key, raw)
				}
			}
		}
	}
}
