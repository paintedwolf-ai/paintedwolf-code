package readerseam

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestReaderBindingsInterleavedSessionsAndIndependentExpectations(t *testing.T) {
	mock := &requests{}
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock))
	h.Start(t)
	ctx := context.Background()

	// Create two distinct project directories with the same basename to ensure
	// overlapping display names cannot cross-contaminate session observations.
	dirA := filepath.Join(t.TempDir(), "shared-workspace")
	dirB := filepath.Join(t.TempDir(), "shared-workspace")
	contractcheck.FailErr(t, "mkdir dirA", os.MkdirAll(dirA, 0o755))
	contractcheck.FailErr(t, "mkdir dirB", os.MkdirAll(dirB, 0o755))
	contractcheck.FailErr(t, "write file A", os.WriteFile(filepath.Join(dirA, "a.txt"), []byte("alpha\n"), 0o600))
	contractcheck.FailErr(t, "write file B", os.WriteFile(filepath.Join(dirB, "b.txt"), []byte("beta\n"), 0o600))
	gittest.InitCommit(t, dirA, "init alpha") // dirA is a Git repo; dirB is NOT a Git repo.

	modeAgent := api.SessionModeAgent
	sessA, err := h.CreateHarnessSession(t, api.CreateSessionRequest{
		ProviderID: "mock",
		Model:      "mock",
		Mode:       &modeAgent,
	}, dirA)
	contractcheck.FailErr(t, "create session A", err)
	modeAsk := api.SessionModeAsk
	const projectB = "11111111-1111-4111-8111-111111111112"
	testdbseed.InsertProject(t, h.DB, projectB)
	testdbseed.InsertProjectRoot(t, h.DB, projectB, dirB)
	sessB, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{
		ProjectID:  projectB,
		ProviderID: "mock",
		Model:      "mock",
		Mode:       &modeAsk,
	}, projectB)
	contractcheck.FailErr(t, "create session B", err)

	reloadedA, err := h.Store.Sessions.Get(h.OwnerCtx(t, ctx), sessA.ID)
	contractcheck.FailErr(t, "reload session A", err)
	reloadedB, err := h.Store.Sessions.Get(h.OwnerCtx(t, ctx), sessB.ID)
	contractcheck.FailErr(t, "reload session B", err)

	obsA, err := h.Sessions.Manager.ReaderFacts.Observe(ctx, reloadedA)
	contractcheck.FailErr(t, "observe session A", err)
	obsB, err := h.Sessions.Manager.ReaderFacts.Observe(ctx, reloadedB)
	contractcheck.FailErr(t, "observe session B", err)

	// Explicitly vary independent boolean/string fields of identical types across the
	// two observations to catch any same-type source swap or cross-session leakage.
	obsA.WebSearch = true
	obsA.CommandExternalHidden = false
	obsA.OnWorkerBranch = false
	obsB.WebSearch = false
	obsB.CommandExternalHidden = true
	obsB.OnWorkerBranch = true

	hostA, err := readerfacts.Derive(obsA)
	contractcheck.FailErr(t, "derive host A", err)
	hostB, err := readerfacts.Derive(obsB)
	contractcheck.FailErr(t, "derive host B", err)

	coordReaderA, err := prompts.NewReader(hostA, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_routing",
		Declared:  true,
	})
	contractcheck.FailErr(t, "new coordinator reader A", err)
	workerProfileID := ""
	for _, p := range hostB.Profiles {
		if p.ID != "" && p.ID != prompts.CoordinatorProfileID {
			workerProfileID = p.ID
			break
		}
	}
	if workerProfileID == "" {
		t.Fatal("no worker tool profile found in hostB.Profiles")
	}
	workerReaderB, err := prompts.NewReader(hostB, prompts.TurnProjection{
		ProfileID: workerProfileID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new worker reader B", err)

	coordVarsA, err := prompts.Vars(coordReaderA.WithVision(true), nil)
	contractcheck.FailErr(t, "Vars(coord A)", err)
	workerVarsB, err := prompts.Vars(workerReaderB.WithVision(false), nil)
	contractcheck.FailErr(t, "Vars(worker B)", err)

	assertInterleavedSessionObservations(t, coordVarsA, workerVarsB, workerProfileID)
	assertAllSixFamiliesPopulated(t, coordVarsA, workerVarsB)
}

func assertInterleavedSessionObservations(t *testing.T, coordVarsA, workerVarsB map[string]any, workerProfileID string) {
	t.Helper()
	// Independent domain assertions for session A (coordinator, agent mode, Git root, web search on).
	assertContractScalar(t, coordVarsA, prompts.ReaderFactIsCoordinator, true)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactSessionMode, "agent")
	assertContractScalar(t, coordVarsA, prompts.ReaderFactHasGit, true)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactHasAnyGitRoot, true)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactWebSearchEnabled, true)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactCommandExternalHidden, false)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactCommandExternalShown, true)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactOnWorkerBranch, false)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactRootCount, 1)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactHasWorkspaceRoots, true)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactMultiRoot, false)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactCapsVision, true)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactSurfaceID, "implement_routing")
	assertContractScalar(t, coordVarsA, prompts.ReaderFactToolProfile, prompts.CoordinatorProfileID)
	assertContractScalar(t, coordVarsA, prompts.ReaderFactVisualReviewCadence, "on_request")
	assertContractScalar(t, coordVarsA, prompts.ReaderFactRecallMayWiden, true)

	// Independent domain assertions for session B (worker, ask mode, non-Git root, web search off).
	assertContractScalar(t, workerVarsB, prompts.ReaderFactIsCoordinator, false)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactSessionMode, "ask")
	assertContractScalar(t, workerVarsB, prompts.ReaderFactHasGit, false)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactHasAnyGitRoot, false)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactWebSearchEnabled, false)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactCommandExternalHidden, true)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactCommandExternalShown, false)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactOnWorkerBranch, true)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactRootCount, 1)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactCapsVision, false)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactSurfaceID, "")
	assertContractScalar(t, workerVarsB, prompts.ReaderFactToolProfile, workerProfileID)
	assertContractScalar(t, workerVarsB, prompts.ReaderFactVisualReviewCadence, "")
	assertContractScalar(t, workerVarsB, prompts.ReaderFactRecallMayWiden, false)

	// Distinct session scratch directories must never leak across sessions.
	scratchA, okA := prompts.ReaderFactSessionScratchDir.Read(coordVarsA)
	scratchB, okB := prompts.ReaderFactSessionScratchDir.Read(workerVarsB)
	if !okA || !okB || scratchA == "" || scratchB == "" || scratchA == scratchB {
		t.Fatalf("scratch dirs must be distinct non-empty session paths: A=%q B=%q", scratchA, scratchB)
	}
}

func assertAllSixFamiliesPopulated(t *testing.T, coordVars, workerVars map[string]any) {
	t.Helper()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "CatalogForConsumers", err)
	vocab, err := prompts.BuildReaderFactVocabulary(eff)
	contractcheck.FailErr(t, "BuildReaderFactVocabulary", err)
	scalars := prompts.DeclaredReaderFactScalars()
	sampleTool := ""
	for name := range vocab.Tools {
		if _, isScalar := scalars["profile_has_"+name]; !isScalar {
			sampleTool = name
			break
		}
	}
	if sampleTool == "" {
		t.Fatal("no non-scalar tool found in vocab.Tools")
	}
	if _, ok := prompts.ReaderFamilyProfileHas.ReadMember(coordVars, sampleTool); !ok {
		t.Fatalf("profile_has_%s missing from coordinator vars", sampleTool)
	}
	if _, ok := prompts.ReaderFamilyProfileCanRequest.ReadMember(coordVars, sampleTool); !ok {
		t.Fatalf("profile_can_request.%s missing from coordinator vars", sampleTool)
	}
	if _, ok := prompts.ReaderFamilyReceiptKind.ReadMember(coordVars, sampleTool); !ok {
		t.Fatalf("receipt_kind.%s missing from coordinator vars", sampleTool)
	}
	if webHasB, ok := prompts.ReaderFamilyProfileHas.ReadMember(workerVars, "web_search"); !ok || webHasB {
		t.Fatalf("worker B with WebSearch=false has profile_has_web_search=(%v,%v), want (false,true)", webHasB, ok)
	}
	programs := toolcontract.DeclaredCommandPrograms()
	if len(programs) == 0 {
		t.Fatal("expected declared command programs")
	}
	if _, ok := prompts.ReaderFamilyCanRun.ReadMember(coordVars, programs[0]); !ok {
		t.Fatalf("can_run.%s missing from coordinator vars", programs[0])
	}
	for kind := range vocab.EvidenceKinds {
		if _, ok := prompts.ReaderFamilyMints.ReadMember(coordVars, kind); !ok {
			t.Fatalf("mints.%s missing from coordinator vars", kind)
		}
		break
	}
	if len(vocab.SkillKeys) > 0 {
		if _, ok := prompts.ReaderFamilyAgentHasSkill.ReadMember(coordVars, vocab.SkillKeys[0]); !ok {
			t.Fatalf("agent_has_skill_%s missing from coordinator vars", vocab.SkillKeys[0])
		}
	}
}

func TestReaderBindingsClosedCatalogEnumerationAndReloadSnapshots(t *testing.T) {
	effV1, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "CatalogForConsumers", err)

	bindingsV1, err := prompts.HostReaderBindings(effV1)
	contractcheck.FailErr(t, "HostReaderBindings(v1)", err)
	vocabV1 := bindingsV1.Vocabulary()

	// Every declared scalar and family from reader-facts.yaml must be bound for both roles.
	for name := range vocabV1.Scalars {
		regs := bindingsV1.ScalarBindings(name)
		if len(regs) == 0 {
			t.Fatalf("scalar %q has no binding in HostReaderBindings", name)
		}
		assertBothRolesCovered(t, name, regs)
	}
	for _, fam := range vocabV1.Families {
		regs := bindingsV1.FamilyBindings(fam.Pattern)
		if len(regs) == 0 {
			t.Fatalf("family %q has no binding in HostReaderBindings", fam.Pattern)
		}
		assertBothRolesCovered(t, fam.Pattern, regs)
	}

	// Capture an in-flight Reader against v1 before catalog reload.
	readerV1, err := prompts.DeclaredReader(effV1, prompts.CoordinatorProfileID)
	contractcheck.FailErr(t, "DeclaredReader(v1)", err)

	// Reload into a customized catalog revision v2 with an added tool and stock skill.
	effV2 := *effV1
	effV2.Revision = effV1.Revision + "-contract-reload-v2"
	effV2.Loaded = maps.Clone(effV1.Loaded)
	effV2.Loaded["tools/schemas/contract_probe_tool"] = extpacks.UnitEffective{
		ID:           "tools/schemas/contract_probe_tool",
		Kind:         "tools",
		WinnerPackID: "custom/ext",
		Content:      []byte("{}"),
	}
	effV2.Loaded["skills/contract-reload-skill"] = extpacks.UnitEffective{
		ID:           "skills/contract-reload-skill",
		Kind:         "skills",
		WinnerPackID: "painted-wolf/platform",
		Content:      []byte("---\nname: contract-reload-skill\ndescription: contract reload test\n---\nbody"),
	}

	readerV2, err := prompts.DeclaredReader(&effV2, prompts.CoordinatorProfileID)
	contractcheck.FailErr(t, "DeclaredReader(v2)", err)

	occ := map[string]any{
		"agent_skills": []prompts.AgentSkillView{{Name: "contract-reload-skill", Description: "contract reload test"}},
	}
	varsV1, err := prompts.Vars(readerV1, occ)
	contractcheck.FailErr(t, "Vars(v1)", err)
	varsV2, err := prompts.Vars(readerV2, occ)
	contractcheck.FailErr(t, "Vars(v2)", err)

	// In-flight v1 Reader must retain v1 catalog domain without v2 additions.
	if _, exists := prompts.ReaderFamilyProfileHas.ReadMember(varsV1, "contract_probe_tool"); exists {
		t.Fatal("in-flight v1 reader must not see v2 tool contract_probe_tool")
	}
	if _, exists := prompts.ReaderFamilyAgentHasSkill.ReadMember(varsV1, "contract_reload_skill"); exists {
		t.Fatal("in-flight v1 reader must not see v2 skill contract_reload_skill")
	}

	// Reloaded v2 Reader must expand both the v2 tool and v2 skill through typed families.
	if offered, ok := prompts.ReaderFamilyProfileHas.ReadMember(varsV2, "contract_probe_tool"); !ok || offered {
		t.Fatalf("v2 reader profile_has_contract_probe_tool = (%v,%v), want (false,true)", offered, ok)
	}
	if active, ok := prompts.ReaderFamilyAgentHasSkill.ReadMember(varsV2, "contract_reload_skill"); !ok || !active {
		t.Fatalf("v2 reader agent_has_skill_contract_reload_skill = (%v,%v), want (true,true)", active, ok)
	}

	// Verify stock error vs extension diagnostic contract remains preserved.
	extCatalog := *effV1
	extCatalog.Revision = ""
	extCatalog.Loaded = maps.Clone(effV1.Loaded)
	extCatalog.Loaded["shared/partials/ext-diag-check.md"] = extpacks.UnitEffective{
		ID:           "shared/partials/ext-diag-check.md",
		Kind:         "shared",
		WinnerPackID: "thirdparty/demo",
		Content:      []byte("{% if profile_has_unknown_ext_tool %}x{% endif %}"),
	}
	notes, err := prompts.CheckTemplateVocabulary(&extCatalog)
	contractcheck.FailErr(t, "CheckTemplateVocabulary(thirdparty)", err)
	if len(notes) != 1 || !strings.Contains(notes[0], "profile_has_unknown_ext_tool") {
		t.Fatalf("expected 1 third-party diagnostic note, got %v", notes)
	}
}

func assertBothRolesCovered(t *testing.T, name string, regs []prompts.ReaderBindingRegistration) {
	t.Helper()
	var coord, worker bool
	for _, r := range regs {
		if r.Applicability.AllRoles {
			coord, worker = true, true
			break
		}
		if slices.Contains(r.Applicability.Roles, prompts.ReaderRoleCoordinator) {
			coord = true
		}
		if slices.Contains(r.Applicability.Roles, prompts.ReaderRoleWorker) {
			worker = true
		}
	}
	if !coord || !worker {
		t.Fatalf("binding %q missing role coverage: coordinator=%v worker=%v", name, coord, worker)
	}
}

func assertContractScalar[T comparable](t *testing.T, vars map[string]any, key prompts.ReaderScalarKey[T], want T) {
	t.Helper()
	got, ok := key.Read(vars)
	if !ok {
		t.Fatalf("scalar %s missing or wrong type in vars", key.Name)
	}
	if got != want {
		t.Fatalf("scalar %s = %v, want %v", key.Name, got, want)
	}
}
