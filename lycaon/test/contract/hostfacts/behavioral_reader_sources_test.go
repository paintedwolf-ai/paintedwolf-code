package hostfacts

import (
	"maps"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

type readerSourceExpectation struct {
	webSearch             bool
	hasGit                bool
	hasAnyGitRoot         bool
	onWorkerBranch        bool
	reviewsConfinedWrites bool
	commandExternalHidden bool
	vision                bool
	rootCount             int
	sessionMode           string
	scratchDir            string
	surfaceID             string
}

func buildControlledObservation(
	t *testing.T,
	eff *extpacks.EffectiveCatalog,
	profiles []sandbox.ToolProfile,
	exp readerSourceExpectation,
	sessionID string,
	rootBasename string,
) readerfacts.Observation {
	t.Helper()
	var roots []projectroot.RootRef
	gitPaths := map[string]bool{}
	for i := range exp.rootCount {
		p := filepath.Join("/virtual", sessionID, rootBasename, string(rune('a'+i)))
		roots = append(roots, projectroot.RootRef{
			ID:        sessionID + "-root-" + string(rune('a'+i)),
			Path:      p,
			IsPrimary: i == 0,
		})
		if i == 0 && exp.hasGit {
			gitPaths[p] = true
		}
		if i > 0 && exp.hasAnyGitRoot {
			gitPaths[p] = true
		}
	}
	posture := gate.PostureBalanced
	if exp.reviewsConfinedWrites {
		posture = gate.PostureStrict
	}
	mode := api.SessionModeAgent
	if exp.sessionMode == string(api.SessionModeAsk) {
		mode = api.SessionModeAsk
	}
	return readerfacts.Observation{
		Session: &api.Session{
			ID:   sessionID,
			Mode: mode,
		},
		Catalog:               eff,
		Profiles:              profiles,
		Roots:                 roots,
		BranchRoot:            "",
		OnWorkerBranch:        exp.onWorkerBranch,
		WebSearch:             exp.webSearch,
		ApprovalPosture:       posture,
		CommandExternalHidden: exp.commandExternalHidden,
		SessionScratchDir:     exp.scratchDir,
		IsRepo:                func(path string) bool { return gitPaths[path] },
	}
}

func assertReaderExpectations(t *testing.T, label string, vars map[string]any, exp readerSourceExpectation) {
	t.Helper()
	assertScalar(t, label, vars, prompts.ReaderFactWebSearchEnabled, exp.webSearch)
	assertScalar(t, label, vars, prompts.ReaderFactHasGit, exp.hasGit)
	assertScalar(t, label, vars, prompts.ReaderFactHasAnyGitRoot, exp.hasAnyGitRoot || exp.hasGit)
	assertScalar(t, label, vars, prompts.ReaderFactOnWorkerBranch, exp.onWorkerBranch)
	assertScalar(t, label, vars, prompts.ReaderFactReviewsConfinedWrites, exp.reviewsConfinedWrites)
	assertScalar(t, label, vars, prompts.ReaderFactCommandExternalHidden, exp.commandExternalHidden)
	assertScalar(t, label, vars, prompts.ReaderFactCommandExternalShown, !exp.commandExternalHidden)
	assertScalar(t, label, vars, prompts.ReaderFactCapsVision, exp.vision)
	assertScalar(t, label, vars, prompts.ReaderFactRootCount, exp.rootCount)
	assertScalar(t, label, vars, prompts.ReaderFactHasWorkspaceRoots, exp.rootCount > 0)
	assertScalar(t, label, vars, prompts.ReaderFactMultiRoot, exp.rootCount > 1)
	assertScalar(t, label, vars, prompts.ReaderFactSessionMode, exp.sessionMode)
	assertScalar(t, label, vars, prompts.ReaderFactSessionScratchDir, exp.scratchDir)
	assertScalar(t, label, vars, prompts.ReaderFactSurfaceID, exp.surfaceID)
	assertScalar(t, label, vars, prompts.ReaderFactToolProfile, prompts.CoordinatorProfileID)
	assertScalar(t, label, vars, prompts.ReaderFactIsCoordinator, true)
}

func assertScalar[T comparable](t *testing.T, label string, vars map[string]any, key prompts.ReaderScalarKey[T], want T) {
	t.Helper()
	got, ok := key.Read(vars)
	if !ok {
		t.Fatalf("%s: scalar %q missing from Reader vars", label, key.Name)
	}
	if got != want {
		t.Fatalf("%s: scalar %q = %v, want %v", label, key.Name, got, want)
	}
}

// TestReaderFactIndependentSourcesAndSiblingSwapPrevention runs the real
// readerfacts.Derive -> prompts.NewReader -> prompts.Vars pipeline over
// single-field perturbations of same-type sibling inputs so swapping any two
// boolean, integer, or string sources fails immediately.
func TestReaderFactIndependentSourcesAndSiblingSwapPrevention(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)

	base := readerSourceExpectation{
		webSearch:             false,
		hasGit:                false,
		hasAnyGitRoot:         false,
		onWorkerBranch:        false,
		reviewsConfinedWrites: false,
		commandExternalHidden: false,
		vision:                false,
		rootCount:             2,
		sessionMode:           string(api.SessionModeAgent),
		scratchDir:            "/scratch/base-session",
		surfaceID:             "implement_routing",
	}

	variants := []struct {
		name     string
		mutate   func(*readerSourceExpectation)
		basename string
	}{
		{name: "baseline_all_false", mutate: func(*readerSourceExpectation) {}, basename: "alpha"},
		{name: "only_web_search", mutate: func(e *readerSourceExpectation) { e.webSearch = true }, basename: "beta"},
		{name: "only_primary_git", mutate: func(e *readerSourceExpectation) { e.hasGit = true }, basename: "gamma"},
		{name: "only_secondary_git_root", mutate: func(e *readerSourceExpectation) { e.hasAnyGitRoot = true }, basename: "delta"},
		{name: "only_worker_branch", mutate: func(e *readerSourceExpectation) { e.onWorkerBranch = true }, basename: "epsilon"},
		{name: "only_reviews_confined_writes", mutate: func(e *readerSourceExpectation) { e.reviewsConfinedWrites = true }, basename: "zeta"},
		{name: "only_command_external_hidden", mutate: func(e *readerSourceExpectation) { e.commandExternalHidden = true }, basename: "eta"},
		{name: "only_caps_vision", mutate: func(e *readerSourceExpectation) { e.vision = true }, basename: "theta"},
		{name: "zero_workspace_roots", mutate: func(e *readerSourceExpectation) { e.rootCount = 0 }, basename: "iota"},
		{name: "single_workspace_root", mutate: func(e *readerSourceExpectation) { e.rootCount = 1 }, basename: "kappa"},
		{name: "ask_mode_and_distinct_scratch", mutate: func(e *readerSourceExpectation) {
			e.sessionMode = string(api.SessionModeAsk)
			e.scratchDir = "/scratch/ask-session-distinct"
		}, basename: "lambda"},
		{name: "distinct_surface_id", mutate: func(e *readerSourceExpectation) {
			e.surfaceID = "implement_investigate"
			e.scratchDir = "/scratch/investigate-distinct"
		}, basename: "mu"},
	}

	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exp := base
			tc.mutate(&exp)
			obs := buildControlledObservation(t, eff, profiles, exp, "sess-"+tc.name, tc.basename)
			hostFacts, err := readerfacts.Derive(obs)
			contractcheck.FailErr(t, "derive host facts", err)

			reader, err := prompts.NewReader(hostFacts, prompts.TurnProjection{
				ProfileID: prompts.CoordinatorProfileID,
				SurfaceID: exp.surfaceID,
				Declared:  true,
			})
			contractcheck.FailErr(t, "build reader", err)
			vars, err := prompts.Vars(reader.WithVision(exp.vision), nil)
			contractcheck.FailErr(t, "render vars", err)

			assertReaderExpectations(t, tc.name, vars, exp)
		})
	}
	t.Logf("exercised %d independent reader source variants over 16 derived/session scalars", len(variants))
}

// TestReaderCrossSessionAndCatalogReloadIsolation verifies that interleaved
// sessions with identical display basenames never leak observations, mutating
// source state after Reader creation does not mutate an existing Reader, and
// interleaved effective catalog revisions stay isolated.
func TestReaderCrossSessionAndCatalogReloadIsolation(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)

	expA := readerSourceExpectation{
		webSearch:             true,
		hasGit:                true,
		hasAnyGitRoot:         true,
		onWorkerBranch:        false,
		reviewsConfinedWrites: true,
		commandExternalHidden: false,
		vision:                true,
		rootCount:             1,
		sessionMode:           string(api.SessionModeAgent),
		scratchDir:            "/scratch/session-a",
		surfaceID:             "implement_routing",
	}
	expB := readerSourceExpectation{
		webSearch:             false,
		hasGit:                false,
		hasAnyGitRoot:         false,
		onWorkerBranch:        true,
		reviewsConfinedWrites: false,
		commandExternalHidden: true,
		vision:                false,
		rootCount:             2,
		sessionMode:           string(api.SessionModeAsk),
		scratchDir:            "/scratch/session-b",
		surfaceID:             "implement_investigate",
	}

	// Both sessions share the exact same project directory basename ("shared-project").
	obsA := buildControlledObservation(t, eff, profiles, expA, "sess-A", "shared-project")
	obsB := buildControlledObservation(t, eff, profiles, expB, "sess-B", "shared-project")

	hostA, err := readerfacts.Derive(obsA)
	contractcheck.FailErr(t, "derive host A", err)
	readerA, err := prompts.NewReader(hostA, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: expA.surfaceID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new reader A", err)
	readerA = readerA.WithVision(expA.vision)

	// Mutate obsA after readerA was captured and derive a fresh readerA2.
	obsA.WebSearch = false
	obsA.CommandExternalHidden = true
	obsA.SessionScratchDir = "/scratch/session-a-mutated"
	hostA2, err := readerfacts.Derive(obsA)
	contractcheck.FailErr(t, "derive mutated host A2", err)
	readerA2, err := prompts.NewReader(hostA2, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: expA.surfaceID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new reader A2", err)
	readerA2 = readerA2.WithVision(false)

	hostB, err := readerfacts.Derive(obsB)
	contractcheck.FailErr(t, "derive host B", err)
	readerB, err := prompts.NewReader(hostB, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: expB.surfaceID,
		Declared:  true,
	})
	contractcheck.FailErr(t, "new reader B", err)
	readerB = readerB.WithVision(expB.vision)

	// Interleave Vars reads: A -> B -> A2 -> A.
	varsA1, err := prompts.Vars(readerA, nil)
	contractcheck.FailErr(t, "Vars(A1)", err)
	varsB, err := prompts.Vars(readerB, nil)
	contractcheck.FailErr(t, "Vars(B)", err)
	varsA2, err := prompts.Vars(readerA2, nil)
	contractcheck.FailErr(t, "Vars(A2)", err)
	varsAAgain, err := prompts.Vars(readerA, nil)
	contractcheck.FailErr(t, "Vars(A again)", err)

	assertReaderExpectations(t, "session-A-captured", varsA1, expA)
	assertReaderExpectations(t, "session-B-interleaved", varsB, expB)
	assertReaderExpectations(t, "session-A-recheck", varsAAgain, expA)

	expAMutated := expA
	expAMutated.webSearch = false
	expAMutated.commandExternalHidden = true
	expAMutated.scratchDir = "/scratch/session-a-mutated"
	expAMutated.vision = false
	assertReaderExpectations(t, "session-A2-fresh", varsA2, expAMutated)

	// Verify catalog reload isolation: clone eff with an extra extension skill in revision B.
	catB := cloneCatalogWithExtensionSkill(eff, "ext-pack/custom", "ext_custom_skill")
	bindingsA, err := prompts.HostReaderBindings(eff)
	contractcheck.FailErr(t, "bindings for catalog A", err)
	bindingsB, err := prompts.HostReaderBindings(catB)
	contractcheck.FailErr(t, "bindings for catalog B", err)
	if bindingsA.Vocabulary().Skills["ext_custom_skill"] {
		t.Fatal("catalog A vocabulary must not observe extension skill from catalog B")
	}
	if !bindingsB.Vocabulary().Skills["ext_custom_skill"] {
		t.Fatal("catalog B vocabulary must include its own extension skill")
	}
}

func cloneCatalogWithExtensionSkill(base *extpacks.EffectiveCatalog, packID, skillName string) *extpacks.EffectiveCatalog {
	cloned := *base
	cloned.Revision = base.Revision + "-ext-" + skillName
	cloned.Loaded = make(map[string]extpacks.UnitEffective, len(base.Loaded)+1)
	maps.Copy(cloned.Loaded, base.Loaded)
	unitID := "skills/" + skillName
	cloned.Loaded[unitID] = extpacks.UnitEffective{
		ID:           unitID,
		WinnerPackID: packID,
		Content:      []byte("---\nname: " + skillName + "\ndescription: Extension skill for isolation check\n---\nBody\n"),
	}
	return &cloned
}
