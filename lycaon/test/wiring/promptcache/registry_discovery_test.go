package promptcache

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/testutil"
)

func assertClassificationValid(t *testing.T, registry, name string, c SourceClassification) {
	t.Helper()
	if c.Tier == "" || c.Lifetime == "" || c.ActivationFixture == "" || c.ExercisedBy == "" {
		t.Fatalf("%s member %q has incomplete classification: %+v", registry, name, c)
	}
}

func TestDynamicRegistryDiscovery(t *testing.T) {
	t.Run("standingPromptInputs", func(t *testing.T) {
		fields := assembly.StandingPromptInputFields()
		if len(fields) == 0 {
			t.Fatal("discovered zero standingPromptInputs fields")
		}
		seen := make(map[string]bool, len(fields))
		for _, field := range fields {
			seen[field] = true
			c, ok := standingPromptFieldClassifications[field]
			if !ok {
				t.Errorf("unclassified standingPromptInputs field %q", field)
				continue
			}
			assertClassificationValid(t, "standingPromptInputs", field, c)
		}
		for field := range standingPromptFieldClassifications {
			if !seen[field] {
				t.Errorf("stale standingPromptInputs classification %q no longer exists", field)
			}
		}
	})

	t.Run("surfaceFacts", func(t *testing.T) {
		facts := surface.FactNames()
		if len(facts) == 0 {
			t.Fatal("discovered zero surface facts")
		}
		seen := make(map[string]bool, len(facts))
		for _, fact := range facts {
			seen[fact] = true
			c, ok := surfaceFactClassifications[fact]
			if !ok {
				t.Errorf("unclassified surface fact %q", fact)
				continue
			}
			assertClassificationValid(t, "surface.FactNames", fact, c)
		}
		for fact := range surfaceFactClassifications {
			if !seen[fact] {
				t.Errorf("stale surface fact classification %q no longer exists", fact)
			}
		}
	})

	t.Run("oarFactCatalogueAndOccurrenceFacts", func(t *testing.T) {
		guards := oar.FactCatalogue()
		if len(guards) == 0 {
			t.Fatal("discovered zero OAR catalogue facts")
		}
		for _, info := range guards {
			c, err := ClassifyOARFact(info, false)
			testutil.FailErr(t, "classify OAR catalogue fact "+info.Name, err)
			assertClassificationValid(t, "oar.FactCatalogue", info.Name, c)
		}

		occurrences := oar.OccurrenceFactCatalogue()
		if len(occurrences) == 0 {
			t.Fatal("discovered zero OAR occurrence facts")
		}
		for _, info := range occurrences {
			c, err := ClassifyOARFact(info, true)
			testutil.FailErr(t, "classify OAR occurrence fact "+info.Name, err)
			assertClassificationValid(t, "oar.OccurrenceFactCatalogue", info.Name, c)
		}
	})

	t.Run("tailProducers", func(t *testing.T) {
		producers := assembly.TailProducerIDs()
		if len(producers) == 0 {
			t.Fatal("discovered zero tail producers")
		}
		seen := make(map[assembly.TailProducerID]bool, len(producers))
		for _, id := range producers {
			seen[id] = true
			c, ok := tailProducerClassifications[id]
			if !ok {
				t.Errorf("unclassified tail producer %q", id)
				continue
			}
			assertClassificationValid(t, "assembly.TailProducerIDs", string(id), c)
		}
		for id := range tailProducerClassifications {
			if !seen[id] {
				t.Errorf("stale tail producer classification %q no longer exists", id)
			}
		}
	})

	t.Run("cutoffTransitionReasons", func(t *testing.T) {
		reasons := history.CutoffTransitionReasons()
		if len(reasons) == 0 {
			t.Fatal("discovered zero cutoff transition reasons")
		}
		seen := make(map[string]bool, len(reasons))
		for _, reason := range reasons {
			seen[reason] = true
			c, ok := cutoffReasonClassifications[reason]
			if !ok {
				t.Errorf("unclassified cutoff transition reason %q", reason)
				continue
			}
			assertClassificationValid(t, "history.CutoffTransitionReasons", reason, c)
		}
		for reason := range cutoffReasonClassifications {
			if !seen[reason] {
				t.Errorf("stale cutoff transition reason classification %q no longer exists", reason)
			}
		}
	})

	t.Run("sessionProducerKinds", func(t *testing.T) {
		kinds := modelcall.RegisteredSessionProducerKinds()
		if len(kinds) == 0 {
			t.Fatal("discovered zero SessionProducerKind members")
		}
		seen := make(map[modelcall.SessionProducerKind]bool, len(kinds))
		for _, kind := range kinds {
			seen[kind] = true
			c, ok := sessionProducerClassifications[kind]
			if !ok {
				t.Errorf("unclassified SessionProducerKind %q", kind)
				continue
			}
			assertClassificationValid(t, "modelcall.SessionProducerKind", string(kind), c)
		}
		for kind := range sessionProducerClassifications {
			if !seen[kind] {
				t.Errorf("stale SessionProducerKind classification %q no longer exists", kind)
			}
		}
	})
}
