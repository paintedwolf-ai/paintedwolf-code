package promptcache

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func assertClassificationValid(t *testing.T, registry, name string, c SourceClassification) {
	t.Helper()
	if c.Tier == "" || c.Lifetime == "" || c.ActivationFixture == "" || c.ExercisedBy == "" {
		t.Fatalf("%s member %q has incomplete classification: %+v", registry, name, c)
	}
}

func TestDynamicRegistryDiscoveryAndEmissionCoverage(t *testing.T) {
	t.Run("actual assembly emissions require declared classification, placement, and observed value change", func(t *testing.T) {
		runRealRequest := func(t *testing.T, name string, posture api.SessionPosture, agentsMD string, seedProgress bool) modelcall.CompletionRequest {
			t.Helper()
			capClient := &provenanceCaptureClient{}
			h := wiring.BuildForTest(t, wiring.WithLLMClient(capClient), wiring.WithoutCoordinatorLoop())
			ctx := h.OwnerCtx(t, t.Context())
			dir := h.ProjectDir(t, name)
			if agentsMD != "" {
				testutil.FailErr(t, "write AGENTS.md", os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(agentsMD), 0o600))
			}
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: posture}, dir)
			testutil.FailErr(t, "create session", err)
			if seedProgress {
				h.SeedProgress(t, ctx, sess.ID)
			}
			_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Inspect "+name+" state.")
			testutil.FailErr(t, "run prompt", err)
			reqs := capClient.coordinatorRequests()
			if len(reqs) == 0 {
				t.Fatalf("captured 0 coordinator requests for %s", name)
			}
			return reqs[0]
		}

		baseReq := runRealRequest(t, "provenance-base", api.SessionPostureVet, "# Policy\nBaseline agents rule v1.\n", false)
		mutReq := runRealRequest(t, "provenance-mutated", api.SessionPostureBuild, "# Policy\nMutated agents rule v2.\n", true)
		if baseReq.Provenance == nil || mutReq.Provenance == nil {
			t.Fatalf("real coordinator requests missing PromptProvenance: base=%v mutated=%v", baseReq.Provenance != nil, mutReq.Provenance != nil)
		}

		exercised := map[string]bool{
			"standing:system_prompt": true,
			"history:agents_md":      true,
			"tail:host-turn-state":   true,
		}
		testutil.FailErr(t, "verify emitted assembly requests", VerifyEmittedAssemblyRequests(baseReq, mutReq, exercised))

		// Negative 1: undeclared named emission must fail by name.
		undeclaredReq := mutReq
		undeclaredReq.Provenance = &modelcall.PromptProvenance{
			AgentID: mutReq.Provenance.AgentID,
			Sources: append(append([]modelcall.PromptSourceEntry(nil), mutReq.Provenance.Sources...), modelcall.PromptSourceEntry{
				SourceID:      "tail:sneaky_unclassified_tail",
				Tier:          modelcall.PromptSourceTierTail,
				ContentDigest: [32]byte{1},
			}),
		}
		err := VerifyEmittedAssemblyRequests(baseReq, undeclaredReq, exercised)
		if err == nil || !strings.Contains(err.Error(), "tail:sneaky_unclassified_tail") {
			t.Fatalf("undeclared emission must fail by name, got: %v", err)
		}

		// Negative 2: unknown ID-less tail block must fail as undeclared.
		unknownAnonReq := mutReq
		unknownAnonReq.Messages = append(append([]api.Message(nil), mutReq.Messages...), api.Message{
			Role:    api.MessageRoleSystem,
			Content: "unmarked anonymous tail block",
		})
		unknownAnonReq.Provenance = &modelcall.PromptProvenance{
			AgentID: mutReq.Provenance.AgentID,
			Sources: append(append([]modelcall.PromptSourceEntry(nil), mutReq.Provenance.Sources...), modelcall.PromptSourceEntry{
				SourceID:      "tail:system:99",
				Tier:          modelcall.PromptSourceTierTail,
				MessageIndex:  len(unknownAnonReq.Messages) - 1,
				ContentDigest: [32]byte{2},
			}),
		}
		err = VerifyEmittedAssemblyRequests(baseReq, unknownAnonReq, exercised)
		if err == nil || !strings.Contains(err.Error(), "tail:system:99") {
			t.Fatalf("unknown ID-less tail block must fail as undeclared, got: %v", err)
		}

		// Negative 3: disabled fixture (no observed value change) must fail by name.
		err = VerifyEmittedAssemblyRequests(baseReq, baseReq, map[string]bool{"history:agents_md": true})
		if err == nil || !strings.Contains(err.Error(), "history:agents_md") {
			t.Fatalf("disabled activation fixture must fail by name, got: %v", err)
		}

		// Negative 4: exercised ID absent from mutated provenance must fail by name.
		err = VerifyEmittedAssemblyRequests(baseReq, mutReq, map[string]bool{"tail:watch_delivery_inject": true})
		if err == nil || !strings.Contains(err.Error(), "tail:watch_delivery_inject") {
			t.Fatalf("missing exercised emission must fail by name, got: %v", err)
		}
	})

	t.Run("surfaceFacts", func(t *testing.T) {
		factMap := surface.SurfaceFacts{}.AsMap()
		facts := make([]string, 0, len(factMap))
		for fact := range factMap {
			facts = append(facts, fact)
		}
		slices.Sort(facts)
		if len(facts) == 0 {
			t.Fatal("discovered zero surface facts")
		}
		seen := make(map[string]bool, len(facts))
		for _, fact := range facts {
			if !surface.IsKnownFact(fact) {
				t.Errorf("surface fact %q from SurfaceFacts.AsMap is not registered in IsKnownFact", fact)
			}
			seen[fact] = true
			c, ok := surfaceFactClassifications[fact]
			if !ok {
				t.Errorf("unclassified surface fact %q", fact)
				continue
			}
			assertClassificationValid(t, "surface.SurfaceFacts", fact, c)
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
		bindings, err := oar.HostBindings(oar.InstalledEngineDeclaration())
		testutil.FailErr(t, "assemble installed OAR bindings", err)
		var occurrences []oar.FactInfo
		for _, info := range guards {
			c, err := ClassifyOARFact(info, false)
			testutil.FailErr(t, "classify OAR catalogue fact "+info.Name, err)
			assertClassificationValid(t, "oar.FactCatalogue", info.Name, c)
			if info.Tier != oar.FactTierHost {
				continue
			}
			for _, binding := range bindings.FactBindings(info.PublishedName) {
				if binding.Capture == oar.CaptureOccurrence {
					occurrences = append(occurrences, info)
					break
				}
			}
		}
		if len(occurrences) == 0 {
			t.Fatal("discovered zero OAR occurrence facts")
		}
		for _, info := range occurrences {
			if !oar.DeclaresCopyFact(info.PublishedName) {
				t.Errorf("OAR occurrence fact %q is not declared in DeclaresCopyFact", info.PublishedName)
			}
			c, err := ClassifyOARFact(info, true)
			testutil.FailErr(t, "classify OAR occurrence fact "+info.Name, err)
			assertClassificationValid(t, "oar.occurrence_facts", info.Name, c)
		}
	})

	t.Run("sessionProducerKinds", func(t *testing.T) {
		kinds := discoverSessionProducerKinds(t)
		if len(kinds) == 0 {
			t.Fatal("discovered zero SessionProducerKind members")
		}
		seen := make(map[modelcall.SessionProducerKind]bool, len(kinds))
		for _, kind := range kinds {
			if _, ok := modelcall.LookupSessionProducer(kind); !ok {
				t.Errorf("SessionProducerKind %q is not registered in LookupSessionProducer", kind)
			}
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

func discoverSessionProducerKinds(t *testing.T) []modelcall.SessionProducerKind {
	t.Helper()
	specs := modelcall.RegisteredSessionProducers()
	out := make([]modelcall.SessionProducerKind, 0, len(specs))
	for _, spec := range specs {
		out = append(out, spec.Kind)
	}
	return out
}

type provenanceCaptureClient struct {
	mu   sync.Mutex
	reqs []modelcall.CompletionRequest
}

func (c *provenanceCaptureClient) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	c.record(req)
	return &modelcall.Completion{Content: "ok"}, nil
}

func (c *provenanceCaptureClient) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.record(req)
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- modelcall.StreamChunk{Content: "ok"}
	ch <- modelcall.StreamChunk{Done: true}
	close(ch)
	return ch, nil
}

func (c *provenanceCaptureClient) record(req modelcall.CompletionRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reqs = append(c.reqs, req)
}

func (c *provenanceCaptureClient) coordinatorRequests() []modelcall.CompletionRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []modelcall.CompletionRequest
	for _, req := range c.reqs {
		if req.Debug.ProducerKind == modelcall.ProducerCoordinator || req.Debug.ProducerKind == "" {
			out = append(out, req)
		}
	}
	return out
}
