package hoststate_test

import (
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func assertSaveAsOnEligibleSchemas(t *testing.T, label string, schemas map[string]map[string]any, want bool) {
	t.Helper()
	checked := 0
	for name, schema := range schemas {
		if _, ok := scratchexport.ToolSupportsSaveAs(name); !ok {
			continue
		}
		checked++
		if got := toolschema.SchemaAcceptsField(schema, "save_as"); got != want {
			t.Fatalf("%s: tool %q save_as=%t, want %t", label, name, got, want)
		}
	}
	if checked == 0 {
		t.Fatalf("%s: vacuous check — expected at least one save_as-eligible tool in schemas", label)
	}
}

func mergedSchemas(a, b map[string]map[string]any) map[string]map[string]any {
	out := make(map[string]map[string]any, len(a)+len(b))
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}

func TestFreezeTurnAuthoritySaveAsScratchMemoAndNegativeControls(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()

	base := hoststate.CoordinatorState{
		ID:          "save-as/coord",
		SessionMode: api.SessionModeAgent,
		Posture:     api.SessionPostureBuild,
		RootCount:   1,
		ProjectChat: true,
		HasGit:      true,
		WebSearch:   true,
	}

	// 1. Alternating present -> absent within the SAME memo lifetime (current + post-load schemas).
	withScratch := base
	withScratch.SessionScratchDir = "/tmp/pw-oracle-scratch"
	authPresent, err := hoststate.FreezeTurnAuthority(ctx, withScratch)
	contractcheck.FailErr(t, "coordinator with scratch", err)
	assertSaveAsOnEligibleSchemas(t, "coord/present/current", authPresent.Schemas, true)
	assertSaveAsOnEligibleSchemas(t, "coord/present/post-load", authPresent.PostLoadSchemas, true)

	noScratch := base
	noScratch.SessionScratchDir = "   "
	authAbsent, err := hoststate.FreezeTurnAuthority(ctx, noScratch)
	contractcheck.FailErr(t, "coordinator without scratch", err)
	assertSaveAsOnEligibleSchemas(t, "coord/absent/current", authAbsent.Schemas, false)
	assertSaveAsOnEligibleSchemas(t, "coord/absent/post-load", authAbsent.PostLoadSchemas, false)

	// 2. Reverse order (absent -> present) on a distinct state key within the same memo lifetime.
	revBase := base
	revBase.ID = "save-as/coord-reverse"
	revBase.WebSearch = false
	revAbsent, err := hoststate.FreezeTurnAuthority(ctx, revBase)
	contractcheck.FailErr(t, "coordinator reverse absent", err)
	assertSaveAsOnEligibleSchemas(t, "coord/reverse-absent/current", revAbsent.Schemas, false)
	assertSaveAsOnEligibleSchemas(t, "coord/reverse-absent/post-load", revAbsent.PostLoadSchemas, false)

	revPresent := revBase
	revPresent.SessionScratchDir = "/tmp/pw-oracle-scratch-rev"
	revAuth, err := hoststate.FreezeTurnAuthority(ctx, revPresent)
	contractcheck.FailErr(t, "coordinator reverse present", err)
	assertSaveAsOnEligibleSchemas(t, "coord/reverse-present/current", revAuth.Schemas, true)
	assertSaveAsOnEligibleSchemas(t, "coord/reverse-present/post-load", revAuth.PostLoadSchemas, true)

	// 3. Negative control: Ask mode (write denied) with scratch present omits save_as.
	askState := withScratch
	askState.SessionMode = api.SessionModeAsk
	askAuth, err := hoststate.FreezeTurnAuthority(ctx, askState)
	contractcheck.FailErr(t, "coordinator Ask mode", err)
	assertSaveAsOnEligibleSchemas(t, "coord/ask/current", askAuth.Schemas, false)
	assertSaveAsOnEligibleSchemas(t, "coord/ask/post-load", askAuth.PostLoadSchemas, false)

	// 4. Negative control: read-only coordinator surface (implement_routing)
	// with scratch present and callable readers omits save_as.
	routingState := withScratch
	routingState.ID = "save-as/coord-routing"
	routingState.TurnProfile.SurfaceID = "implement_routing"
	routingAuth, err := hoststate.FreezeTurnAuthority(ctx, routingState)
	contractcheck.FailErr(t, "coordinator implement_routing", err)
	if !scratchexport.HasEffectiveReader(routingAuth.Offered) {
		t.Fatalf("expected implement_routing coordinator to have a callable reader, offered=%v", routingAuth.Offered)
	}
	assertSaveAsOnEligibleSchemas(t, "coord/implement_routing/all", mergedSchemas(routingAuth.Schemas, routingAuth.PostLoadSchemas), false)
}

func TestFreezeWorkerAuthoritySaveAsScratchMemoAndNegativeControls(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()

	base := hoststate.WorkerState{
		ID:                "save-as/worker",
		AgentID:           orchestration.ProfileImplementer,
		ToolProfile:       "implement",
		Posture:           api.SessionPostureBuild,
		ParentSessionMode: api.SessionModeAgent,
		BranchView:        hoststate.BranchMainGit,
		RootCount:         1,
		HasGit:            true,
		WebSearch:         true,
	}

	// 1. Alternating present -> absent within the SAME memo lifetime.
	withScratch := base
	withScratch.SessionScratchDir = "/tmp/pw-worker-scratch"
	authPresent, err := hoststate.FreezeWorkerAuthority(ctx, withScratch)
	contractcheck.FailErr(t, "worker with scratch", err)
	assertSaveAsOnEligibleSchemas(t, "worker/present/current", authPresent.Schemas, true)

	noScratch := base
	noScratch.SessionScratchDir = ""
	authAbsent, err := hoststate.FreezeWorkerAuthority(ctx, noScratch)
	contractcheck.FailErr(t, "worker without scratch", err)
	assertSaveAsOnEligibleSchemas(t, "worker/absent/current", authAbsent.Schemas, false)

	// 2. Reverse order (absent -> present) on a distinct state key within the same memo lifetime.
	revBase := base
	revBase.ID = "save-as/worker-reverse"
	revBase.WebSearch = false
	revAbsent, err := hoststate.FreezeWorkerAuthority(ctx, revBase)
	contractcheck.FailErr(t, "worker reverse absent", err)
	assertSaveAsOnEligibleSchemas(t, "worker/reverse-absent/current", revAbsent.Schemas, false)

	revPresent := revBase
	revPresent.SessionScratchDir = "/tmp/pw-worker-scratch-rev"
	revAuth, err := hoststate.FreezeWorkerAuthority(ctx, revPresent)
	contractcheck.FailErr(t, "worker reverse present", err)
	assertSaveAsOnEligibleSchemas(t, "worker/reverse-present/current", revAuth.Schemas, true)

	// 3. Negative control: Ask parent session (write denied) with scratch present omits save_as.
	askWorker := withScratch
	askWorker.ParentSessionMode = api.SessionModeAsk
	askAuth, err := hoststate.FreezeWorkerAuthority(ctx, askWorker)
	contractcheck.FailErr(t, "worker Ask parent", err)
	assertSaveAsOnEligibleSchemas(t, "worker/ask/current", askAuth.Schemas, false)

	// 4. Negative control: Agent-mode explore_readonly worker with scratch
	// present and callable readers (command/python/recall) omits save_as
	// because the profile denies write/mutation.
	roWorker := withScratch
	roWorker.ID = "save-as/worker-explore-readonly"
	roWorker.AgentID = "explorer"
	roWorker.ToolProfile = "explore_readonly"
	roAuth, err := hoststate.FreezeWorkerAuthority(ctx, roWorker)
	contractcheck.FailErr(t, "worker explore_readonly", err)
	if !scratchexport.HasEffectiveReader(roAuth.Offered) {
		t.Fatalf("expected explore_readonly worker to have a callable reader, offered=%v", roAuth.Offered)
	}
	assertSaveAsOnEligibleSchemas(t, "worker/explore_readonly/all", mergedSchemas(roAuth.Schemas, roAuth.PostLoadSchemas), false)

	// 5. Negative control: no-reader worker profile (web_research) omits save_as even with scratch present.
	noReaderWorker := withScratch
	noReaderWorker.AgentID = "web-researcher"
	noReaderWorker.ToolProfile = "web_research"
	noReaderAuth, err := hoststate.FreezeWorkerAuthority(ctx, noReaderWorker)
	contractcheck.FailErr(t, "worker web_research no-reader", err)
	if scratchexport.HasEffectiveReader(noReaderAuth.Offered) {
		t.Fatalf("expected web_research worker to have no callable reader, offered=%v", noReaderAuth.Offered)
	}
	assertSaveAsOnEligibleSchemas(t, "worker/web_research/all", mergedSchemas(noReaderAuth.Schemas, noReaderAuth.PostLoadSchemas), false)
}
