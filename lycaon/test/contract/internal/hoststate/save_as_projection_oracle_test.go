package hoststate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// assertSaveAsOnEligibleSchemas checks every save_as producer in the current
// and post-load schemas. A producer may be offered now or only after loading,
// so the check is vacuous only when neither set has one.
func assertSaveAsOnEligibleSchemas(t *testing.T, label string, want bool, sets ...map[string]map[string]any) {
	t.Helper()
	checked := 0
	for _, schemas := range sets {
		for name, schema := range schemas {
			if !scratchexport.ToolSupportsSaveAs(name) {
				continue
			}
			checked++
			if got := toolschema.SchemaAcceptsField(schema, "save_as"); got != want {
				t.Fatalf("%s: tool %q save_as=%t, want %t", label, name, got, want)
			}
		}
	}
	if checked == 0 {
		t.Fatalf("%s: vacuous check — expected at least one save_as-eligible tool in schemas", label)
	}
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
	assertSaveAsOnEligibleSchemas(t, "coord/present", true, authPresent.Schemas, authPresent.PostLoadSchemas)

	noScratch := base
	noScratch.SessionScratchDir = "   "
	authAbsent, err := hoststate.FreezeTurnAuthority(ctx, noScratch)
	contractcheck.FailErr(t, "coordinator without scratch", err)
	assertSaveAsOnEligibleSchemas(t, "coord/absent", false, authAbsent.Schemas, authAbsent.PostLoadSchemas)

	// 2. Reverse order (absent -> present) on a distinct state key within the same memo lifetime.
	revBase := base
	revBase.ID = "save-as/coord-reverse"
	revBase.WebSearch = false
	revAbsent, err := hoststate.FreezeTurnAuthority(ctx, revBase)
	contractcheck.FailErr(t, "coordinator reverse absent", err)
	assertSaveAsOnEligibleSchemas(t, "coord/reverse-absent", false, revAbsent.Schemas, revAbsent.PostLoadSchemas)

	revPresent := revBase
	revPresent.SessionScratchDir = "/tmp/pw-oracle-scratch-rev"
	revAuth, err := hoststate.FreezeTurnAuthority(ctx, revPresent)
	contractcheck.FailErr(t, "coordinator reverse present", err)
	assertSaveAsOnEligibleSchemas(t, "coord/reverse-present", true, revAuth.Schemas, revAuth.PostLoadSchemas)

	// 3. Negative control: Ask mode (write denied) with scratch present omits save_as.
	askState := withScratch
	askState.SessionMode = api.SessionModeAsk
	askAuth, err := hoststate.FreezeTurnAuthority(ctx, askState)
	contractcheck.FailErr(t, "coordinator Ask mode", err)
	assertSaveAsOnEligibleSchemas(t, "coord/ask", false, askAuth.Schemas, askAuth.PostLoadSchemas)

	// 4. Negative control: read-only coordinator surface (implement_routing)
	// with scratch present and callable readers omits save_as.
	routingState := withScratch
	routingState.ID = "save-as/coord-routing"
	routingState.TurnProfile.SurfaceID = "implement_routing"
	routingAuth, err := hoststate.FreezeTurnAuthority(ctx, routingState)
	contractcheck.FailErr(t, "coordinator implement_routing", err)
	routingReach := toolreach.Freeze(routingAuth.Offered, routingAuth.Plan).WithProgramTable(routingAuth.ProgramTable)
	if !scratchexport.HasEffectiveReader(routingReach) {
		t.Fatalf("expected implement_routing coordinator to have a callable reader, offered=%v", routingAuth.Offered)
	}
	assertSaveAsOnEligibleSchemas(t, "coord/implement_routing/all", false, routingAuth.Schemas, routingAuth.PostLoadSchemas)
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
	assertSaveAsOnEligibleSchemas(t, "worker/present", true, authPresent.Schemas, authPresent.PostLoadSchemas)

	noScratch := base
	noScratch.SessionScratchDir = ""
	authAbsent, err := hoststate.FreezeWorkerAuthority(ctx, noScratch)
	contractcheck.FailErr(t, "worker without scratch", err)
	assertSaveAsOnEligibleSchemas(t, "worker/absent", false, authAbsent.Schemas, authAbsent.PostLoadSchemas)

	// 2. Reverse order (absent -> present) on a distinct state key within the same memo lifetime.
	revBase := base
	revBase.ID = "save-as/worker-reverse"
	revBase.WebSearch = false
	revAbsent, err := hoststate.FreezeWorkerAuthority(ctx, revBase)
	contractcheck.FailErr(t, "worker reverse absent", err)
	assertSaveAsOnEligibleSchemas(t, "worker/reverse-absent", false, revAbsent.Schemas, revAbsent.PostLoadSchemas)

	revPresent := revBase
	revPresent.SessionScratchDir = "/tmp/pw-worker-scratch-rev"
	revAuth, err := hoststate.FreezeWorkerAuthority(ctx, revPresent)
	contractcheck.FailErr(t, "worker reverse present", err)
	assertSaveAsOnEligibleSchemas(t, "worker/reverse-present", true, revAuth.Schemas, revAuth.PostLoadSchemas)

	// 3. Negative control: Ask parent session (write denied) with scratch present omits save_as.
	askWorker := withScratch
	askWorker.ParentSessionMode = api.SessionModeAsk
	askAuth, err := hoststate.FreezeWorkerAuthority(ctx, askWorker)
	contractcheck.FailErr(t, "worker Ask parent", err)
	assertSaveAsOnEligibleSchemas(t, "worker/ask", false, askAuth.Schemas, askAuth.PostLoadSchemas)

	// 4. Negative control: Agent-mode explore_readonly worker with scratch
	// present and callable readers (command/python/recall) omits save_as
	// because the profile denies write/mutation.
	roWorker := withScratch
	roWorker.ID = "save-as/worker-explore-readonly"
	roWorker.AgentID = "explorer"
	roWorker.ToolProfile = "explore_readonly"
	roAuth, err := hoststate.FreezeWorkerAuthority(ctx, roWorker)
	contractcheck.FailErr(t, "worker explore_readonly", err)
	roReach := toolreach.Freeze(roAuth.Offered, roAuth.Plan).WithProgramTable(roAuth.ProgramTable)
	if !scratchexport.HasEffectiveReader(roReach) {
		t.Fatalf("expected explore_readonly worker to have a callable reader, offered=%v", roAuth.Offered)
	}
	assertSaveAsOnEligibleSchemas(t, "worker/explore_readonly/all", false, roAuth.Schemas, roAuth.PostLoadSchemas)

	// 5. Negative control: no-reader worker profile (web_research) omits save_as even with scratch present.
	noReaderWorker := withScratch
	noReaderWorker.AgentID = "web-researcher"
	noReaderWorker.ToolProfile = "web_research"
	noReaderAuth, err := hoststate.FreezeWorkerAuthority(ctx, noReaderWorker)
	contractcheck.FailErr(t, "worker web_research no-reader", err)
	noReaderReach := toolreach.Freeze(noReaderAuth.Offered, noReaderAuth.Plan).WithProgramTable(noReaderAuth.ProgramTable)
	if scratchexport.HasEffectiveReader(noReaderReach) {
		t.Fatalf("expected web_research worker to have no callable reader, offered=%v", noReaderAuth.Offered)
	}
	assertSaveAsOnEligibleSchemas(t, "worker/web_research/all", false, noReaderAuth.Schemas, noReaderAuth.PostLoadSchemas)
}
