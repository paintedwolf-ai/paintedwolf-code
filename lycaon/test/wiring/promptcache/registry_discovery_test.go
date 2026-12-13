package promptcache

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func assertClassificationValid(t *testing.T, registry, name string, c SourceClassification) {
	t.Helper()
	if c.Tier == "" || c.Lifetime == "" || c.ActivationFixture == "" || c.ExercisedBy == "" {
		t.Fatalf("%s member %q has incomplete classification: %+v", registry, name, c)
	}
}

func TestDynamicRegistryDiscoveryAndEmissionCoverage(t *testing.T) {
	t.Run("actual assembly emissions require declared classification, placement, and observed value change", func(t *testing.T) {
		baseMsgs := []api.Message{
			{Role: api.MessageRoleSystem, Content: "core standing v1"},
			{ID: "agents_md", Role: api.MessageRoleSystem, Content: "root agents v1", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h1", Role: api.MessageRoleUser, Content: "history row", Ord: 1, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{ID: "command_jobs_inject", Role: api.MessageRoleSystem, Content: "jobs v1"},
			{ID: "turn_state_inject", Role: api.MessageRoleSystem, Content: "turn v1"},
		}
		mutatedMsgs := append([]api.Message(nil), baseMsgs...)
		mutatedMsgs[0].Content = "core standing v2"
		mutatedMsgs[3].Content = "jobs v2"
		mutatedMsgs[4].Content = "turn v2"

		baseProv := assembly.BuildPromptProvenance(baseMsgs, nil, "s1", "coord", "rev1")
		mutProv := assembly.BuildPromptProvenance(mutatedMsgs, nil, "s1", "coord", "rev2")
		exercised := map[string]bool{
			"standing:system_prompt":   true,
			"tail:command_jobs_inject": true,
			"tail:turn_state_inject":   true,
		}
		testutil.FailErr(t, "verify emitted assembly sources", VerifyEmittedAssemblySources(baseProv, mutProv, exercised))

		// Negative 1: undeclared emission must fail by name.
		undeclaredMsgs := append(append([]api.Message(nil), mutatedMsgs...), api.Message{
			ID:      "sneaky_unclassified_tail",
			Role:    api.MessageRoleSystem,
			Content: "unclassified dynamic block",
		})
		undeclaredProv := assembly.BuildPromptProvenance(undeclaredMsgs, nil, "s1", "coord", "rev3")
		err := VerifyEmittedAssemblySources(baseProv, undeclaredProv, exercised)
		if err == nil || !strings.Contains(err.Error(), "tail:sneaky_unclassified_tail") {
			t.Fatalf("undeclared emission must fail by name, got: %v", err)
		}

		// Negative 2: disabled fixture (no observed value change) must fail by name.
		disabledExercised := map[string]bool{"standing:agents_md": true}
		err = VerifyEmittedAssemblySources(baseProv, mutProv, disabledExercised)
		if err == nil || !strings.Contains(err.Error(), "standing:agents_md") {
			t.Fatalf("disabled activation fixture must fail by name, got: %v", err)
		}
	})

	t.Run("cutoff transition outcomes validate against manifest and fail undeclared reasons by name", func(t *testing.T) {
		for reason, cls := range cutoffReasonClassifications {
			assertClassificationValid(t, "cutoffTransitionReasons", reason, cls)
			testutil.FailErr(t, "verify "+reason, VerifyCutoffTransitionReason(reason))
		}
		err := VerifyCutoffTransitionReason("unclassified_cutoff_reason")
		if err == nil || !strings.Contains(err.Error(), "unclassified_cutoff_reason") {
			t.Fatalf("undeclared cutoff transition reason must fail by name, got: %v", err)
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
