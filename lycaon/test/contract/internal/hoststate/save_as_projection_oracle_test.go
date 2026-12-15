package hoststate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func assertSaveAsPresenceOnEligibleSchemas(t *testing.T, label string, schemas map[string]map[string]any, want bool) {
	t.Helper()
	checked := 0
	for name, schema := range schemas {
		if !scratchexport.IsToolEligible(name) {
			continue
		}
		checked++
		got := toolschema.SchemaAcceptsField(schema, "save_as")
		if got != want {
			t.Fatalf("%s: tool %q save_as=%t, want %t", label, name, got, want)
		}
	}
	if checked == 0 {
		t.Fatalf("%s: expected at least one save_as-eligible tool in schemas", label)
	}
}

func TestFreezeTurnAuthoritySaveAsScratchMemoAndNegativeControls(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()

	base := hoststate.CoordinatorState{
		ID:          "save-as/coord",
		SessionMode: api.SessionModeAgent,
		RootCount:   1,
		ProjectChat: true,
		HasGit:      true,
		WebSearch:   true,
	}

	// 1. Alternating present -> absent -> present within the SAME memo lifetime.
	withScratch := base
	withScratch.SessionScratchDir = "/tmp/pw-oracle-scratch"
	authPresent1, err := hoststate.FreezeTurnAuthority(ctx, withScratch)
	contractcheck.FailErr(t, "coordinator with scratch", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "coord/present-1/current", authPresent1.Schemas, true)
	if len(authPresent1.PostLoadSchemas) > 0 {
		for name, schema := range authPresent1.PostLoadSchemas {
			if scratchexport.IsToolEligible(name) && !toolschema.SchemaAcceptsField(schema, "save_as") {
				t.Fatalf("coord/present-1/post-load: eligible tool %q missing save_as", name)
			}
		}
	}

	noScratch := base
	noScratch.SessionScratchDir = "   "
	authAbsent, err := hoststate.FreezeTurnAuthority(ctx, noScratch)
	contractcheck.FailErr(t, "coordinator without scratch", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "coord/absent/current", authAbsent.Schemas, false)
	for name, schema := range authAbsent.PostLoadSchemas {
		if scratchexport.IsToolEligible(name) && toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("coord/absent/post-load: eligible tool %q must omit save_as", name)
		}
	}

	// Reverse order check (absent -> present) on a distinct state key.
	revBase := base
	revBase.ID = "save-as/coord-reverse"
	revBase.WebSearch = false
	revAbsent, err := hoststate.FreezeTurnAuthority(ctx, revBase)
	contractcheck.FailErr(t, "coordinator reverse absent", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "coord/reverse-absent/current", revAbsent.Schemas, false)

	revPresent := revBase
	revPresent.SessionScratchDir = "/tmp/pw-oracle-scratch-rev"
	revAuth, err := hoststate.FreezeTurnAuthority(ctx, revPresent)
	contractcheck.FailErr(t, "coordinator reverse present", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "coord/reverse-present/current", revAuth.Schemas, true)

	// 2. Negative control: Ask mode (write denied) with scratch present omits save_as.
	askState := withScratch
	askState.SessionMode = api.SessionModeAsk
	askAuth, err := hoststate.FreezeTurnAuthority(ctx, askState)
	contractcheck.FailErr(t, "coordinator Ask mode", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "coord/ask/current", askAuth.Schemas, false)
	for name, schema := range askAuth.PostLoadSchemas {
		if scratchexport.IsToolEligible(name) && toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("coord/ask/post-load: eligible tool %q must omit save_as", name)
		}
	}

	// 3. Negative control: read-only routing surface with scratch present omits save_as.
	roState := withScratch
	roState.TurnProfile = surface.TurnProfile{SurfaceID: "implement_routing"}
	roAuth, err := hoststate.FreezeTurnAuthority(ctx, roState)
	contractcheck.FailErr(t, "coordinator implement_routing", err)
	for name, schema := range roAuth.Schemas {
		if scratchexport.IsToolEligible(name) && toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("coord/implement_routing/current: eligible tool %q must omit save_as", name)
		}
	}
	for name, schema := range roAuth.PostLoadSchemas {
		if scratchexport.IsToolEligible(name) && toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("coord/implement_routing/post-load: eligible tool %q must omit save_as", name)
		}
	}
}

func TestFreezeWorkerAuthoritySaveAsScratchMemoAndNegativeControls(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()

	base := hoststate.WorkerState{
		ID:                "save-as/worker",
		AgentID:           orchestration.ProfileImplementer,
		ToolProfile:       orchestration.ProfileImplementer,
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
	assertSaveAsPresenceOnEligibleSchemas(t, "worker/present/current", authPresent.Schemas, true)
	for name, schema := range authPresent.PostLoadSchemas {
		if scratchexport.IsToolEligible(name) && !toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("worker/present/post-load: eligible tool %q missing save_as", name)
		}
	}

	noScratch := base
	noScratch.SessionScratchDir = ""
	authAbsent, err := hoststate.FreezeWorkerAuthority(ctx, noScratch)
	contractcheck.FailErr(t, "worker without scratch", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "worker/absent/current", authAbsent.Schemas, false)
	for name, schema := range authAbsent.PostLoadSchemas {
		if scratchexport.IsToolEligible(name) && toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("worker/absent/post-load: eligible tool %q must omit save_as", name)
		}
	}

	// Reverse order check (absent -> present) on a distinct state key.
	revBase := base
	revBase.ID = "save-as/worker-reverse"
	revBase.WebSearch = false
	revAbsent, err := hoststate.FreezeWorkerAuthority(ctx, revBase)
	contractcheck.FailErr(t, "worker reverse absent", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "worker/reverse-absent/current", revAbsent.Schemas, false)

	revPresent := revBase
	revPresent.SessionScratchDir = "/tmp/pw-worker-scratch-rev"
	revAuth, err := hoststate.FreezeWorkerAuthority(ctx, revPresent)
	contractcheck.FailErr(t, "worker reverse present", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "worker/reverse-present/current", revAuth.Schemas, true)

	// 2. Negative control: Ask parent session (write denied) with scratch present omits save_as.
	askWorker := withScratch
	askWorker.ParentSessionMode = api.SessionModeAsk
	askAuth, err := hoststate.FreezeWorkerAuthority(ctx, askWorker)
	contractcheck.FailErr(t, "worker Ask parent", err)
	assertSaveAsPresenceOnEligibleSchemas(t, "worker/ask/current", askAuth.Schemas, false)
	for name, schema := range askAuth.PostLoadSchemas {
		if scratchexport.IsToolEligible(name) && toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("worker/ask/post-load: eligible tool %q must omit save_as", name)
		}
	}

	// 3. Negative control: read-only worker profile (researcher) with scratch present omits save_as.
	roWorker := withScratch
	roWorker.AgentID = orchestration.ProfileResearcher
	roWorker.ToolProfile = orchestration.ProfileResearcher
	roAuth, err := hoststate.FreezeWorkerAuthority(ctx, roWorker)
	contractcheck.FailErr(t, "worker researcher read-only", err)
	for name, schema := range roAuth.Schemas {
		if scratchexport.IsToolEligible(name) && toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("worker/researcher/current: eligible tool %q must omit save_as", name)
		}
	}
	for name, schema := range roAuth.PostLoadSchemas {
		if scratchexport.IsToolEligible(name) && toolschema.SchemaAcceptsField(schema, "save_as") {
			t.Fatalf("worker/researcher/post-load: eligible tool %q must omit save_as", name)
		}
	}
}
