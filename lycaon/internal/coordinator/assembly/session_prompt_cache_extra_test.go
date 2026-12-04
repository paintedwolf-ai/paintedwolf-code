package assembly

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
)

func TestSessionPromptCacheStableHit(t *testing.T) {
	var cache SessionPromptCache
	in := standingPromptInputs{
		PromptRevision: "prompt-revision",
		Profile:        standingProfileInputs{SurfaceID: "implement_routing"},
		RootCount:      1,
	}
	key, err := in.cacheKey()
	if err != nil {
		t.Fatalf("cacheKey: %v", err)
	}
	cache.StoreStable("s1", key, "cached prompt")
	got, ok := cache.LoadStable("s1", key)
	if !ok || got != "cached prompt" {
		t.Fatalf("cache miss: ok=%v got=%q", ok, got)
	}
	if _, ok := cache.LoadStable("s1", key+"x"); ok {
		t.Fatal("expected miss on key change")
	}
	in2 := in
	in2.PromptRevision = "next-prompt-revision"
	changedRevision, err := in2.cacheKey()
	if err != nil {
		t.Fatalf("cacheKey changed: %v", err)
	}
	if changedRevision == key {
		t.Fatal("prompt source revision must participate in stable cache identity")
	}
}

func TestStablePromptKeyFollowsEveryRenderedRoot(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	plan, err := prompts.CompileSurfacePlan("implement_routing", 2)
	if err != nil {
		t.Fatalf("CompileSurfacePlan: %v", err)
	}
	key := func(label, path, scratch string, reviewsConfinedWrites, externalHidden bool) string {
		t.Helper()
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:              profiles,
			RootCount:             2,
			WebSearch:             true,
			SessionScratchDir:     scratch,
			ReviewsConfinedWrites: reviewsConfinedWrites,
			CommandExternalHidden: externalHidden,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: "implement_routing",
			Plan:      plan,
			Offered:   (plan).ImmediateNames(),
		})
		if err != nil {
			t.Fatalf("NewReader: %v", err)
		}
		v := map[string]any{
			"workspace_roots": []map[string]any{
				{"label": "api", "path": "/abs/api", "is_primary": true},
				{"label": label, "path": path, "is_primary": false},
			},
		}
		in := standingPromptInputs{
			PromptRevision: "prompt-revision",
			Profile:        standingProfileInputs{SurfaceID: "implement_routing"},
			Vars:           v,
			RootCount:      2,
		}.withReader(reader)
		k, err := in.cacheKey()
		if err != nil {
			t.Fatalf("cacheKey: %v", err)
		}
		return k
	}
	base := key("web", "/abs/web", "/scratch/s1", false, false)
	for name, changed := range map[string]string{
		"renamed":                 key("site", "/abs/web", "/scratch/s1", false, false),
		"scratch":                 key("web", "/abs/web", "/scratch/s2", false, false),
		"reviews_confined_writes": key("web", "/abs/web", "/scratch/s1", true, false),
		"command_external_hidden": key("web", "/abs/web", "/scratch/s1", false, true),
	} {
		if changed == base {
			t.Fatalf("%s root set kept the cached stable prompt", name)
		}
	}
	// A host path move under the same ID and label does not change the
	// standing prompt or its cache key.
	if moved := key("web", "/abs/new-web", "/scratch/s1", false, false); moved != base {
		t.Fatalf("path-only moved root set changed the stable prompt key: got %q want %q", moved, base)
	}
	if key("web", "/abs/web", "/scratch/s1", false, false) != base {
		t.Fatal("identical root set changed the stable prompt key")
	}
}

// Review 012-fp02-review: renderStandingPrompt and standingPromptInputs.cacheKey
// enforce the exact same boundary: project_dir and workspace_roots[].path are
// withheld from standing renders so a stable move preserves both cache key and
// rendered bytes (including for diagnostic prompt dumps), while supported fact
// changes (e.g. label/variable rename) invalidate the cache and update output.
func TestStandingPromptRenderAndCacheKeyEnforceSameBoundaryOnMove(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	plans, err := surface.CompileToolPlans(2)
	if err != nil {
		t.Fatalf("CompileToolPlans: %v", err)
	}
	plan := plans["implement_investigate"]
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:          profiles,
		RootCount:         2,
		WebSearch:         true,
		SessionScratchDir: "/scratch/s1",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      plan,
		Offered:   plan.ImmediateNames(),
	})
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})

	makeInputs := func(webLabel, webVar, webPath string) standingPromptInputs {
		return standingPromptInputs{
			PromptRevision: "rev-1",
			Profile:        standingProfileInputs{SurfaceID: "implement_investigate"},
			Vars: map[string]any{
				"project_dir": "/abs/api",
				"workspace_roots": []map[string]any{
					{"label": "api", "variable": "api", "path": "/abs/api", "is_primary": true, "is_active": true},
					{"label": webLabel, "variable": webVar, "path": webPath, "is_primary": false, "is_active": false},
				},
			},
			RootCount:        2,
			WebSearchEnabled: true,
		}.withReader(reader)
	}

	beforeIn := makeInputs("web", "web", "/abs/web")
	movedIn := makeInputs("web", "web", "/abs/moved-web")
	renamedIn := makeInputs("site", "site", "/abs/moved-web")

	beforeKey, err := beforeIn.cacheKey()
	if err != nil {
		t.Fatalf("beforeIn.cacheKey: %v", err)
	}
	movedKey, err := movedIn.cacheKey()
	if err != nil {
		t.Fatalf("movedIn.cacheKey: %v", err)
	}
	renamedKey, err := renamedIn.cacheKey()
	if err != nil {
		t.Fatalf("renamedIn.cacheKey: %v", err)
	}
	if movedKey != beforeKey {
		t.Fatalf("stable move changed standing cache key: before=%q moved=%q", beforeKey, movedKey)
	}
	if renamedKey == beforeKey {
		t.Fatalf("rename kept standing cache key %q", beforeKey)
	}

	beforeOut, err := renderStandingPrompt(t.Context(), pe, beforeIn)
	if err != nil {
		t.Fatalf("renderStandingPrompt before: %v", err)
	}
	movedOut, err := renderStandingPrompt(t.Context(), pe, movedIn)
	if err != nil {
		t.Fatalf("renderStandingPrompt moved: %v", err)
	}
	renamedOut, err := renderStandingPrompt(t.Context(), pe, renamedIn)
	if err != nil {
		t.Fatalf("renderStandingPrompt renamed: %v", err)
	}
	if beforeOut != movedOut {
		t.Fatal("stable move changed standing prompt bytes")
	}
	if beforeOut == renamedOut {
		t.Fatal("rename did not update standing prompt bytes")
	}
	if strings.Contains(beforeOut, "/abs/web") || strings.Contains(movedOut, "/abs/moved-web") {
		t.Fatal("standing prompt leaked host absolute path")
	}
	if !strings.Contains(renamedOut, "$site") {
		t.Fatal("renamed standing prompt missing new variable $site")
	}

	// Verify standingPromptVars enforces the exact same stripping at the render
	// boundary so even a custom overlay template cannot observe volatile paths.
	cleaned := standingPromptVars(beforeIn.Vars)
	if _, hasProjectDir := cleaned["project_dir"]; hasProjectDir {
		t.Fatal("standingPromptVars leaked project_dir to standing render boundary")
	}
	for _, row := range cleaned["workspace_roots"].([]map[string]any) {
		if _, hasPath := row["path"]; hasPath {
			t.Fatalf("standingPromptVars leaked workspace_roots[].path: %+v", row)
		}
	}
}
