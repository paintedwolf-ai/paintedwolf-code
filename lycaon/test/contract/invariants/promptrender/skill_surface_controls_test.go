package promptrender

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestSkillSurfaceDeliveryControls(t *testing.T) {
	stock, err := LoadStock(t.Context())
	contractcheck.FailErr(t, "load stock", err)

	// Tool-event trigger ignores floor-only tools and picks a real loadable offered tool.
	floorOnly := hoststate.TurnAuthority{
		Offered: []string{"skills_read"},
		Plan:    toolsurface.Compile([]string{"skills_read"}, []string{"secret_generate"}),
	}
	got, err := toolEventTrigger(floorOnly)
	contractcheck.FailErr(t, "floor-only trigger", err)
	if got != "" {
		t.Fatalf("floor-only turn selected tool-event trigger %q, want empty", got)
	}
	withLoaded := hoststate.TurnAuthority{
		Offered: []string{"skills_read", "secret_generate"},
		Plan:    toolsurface.Compile([]string{"skills_read"}, []string{"secret_generate"}),
	}
	got, err = toolEventTrigger(withLoaded)
	contractcheck.FailErr(t, "loaded trigger", err)
	if got != "secret_generate" {
		t.Fatalf("loaded turn selected tool-event trigger %q, want secret_generate", got)
	}

	reader, err := toolvocabtest.ReaderHolding(map[string]bool{"skills_read": true, "secret_generate": true})
	contractcheck.FailErr(t, "build reader", err)
	withLoaded.Reader = reader
	inj := prompts.NewInjectRenderer(stock.Engine())
	skWithRes := skills.Skill{Name: "alpha", Resources: []string{"references/guide.md"}}
	roster := []skills.Skill{skWithRes, {Name: "beta"}}
	bodies := map[string]string{
		"alpha": "See [guide](references/guide.md) for details.",
		"beta":  "Standalone procedure body.",
	}
	var validAudit SkillSurfaceAudit
	verifySkillInjections(t.Context(), inj, "valid", prompts.CoordinatorProfileID, withLoaded, roster, bodies, &validAudit)
	if len(validAudit.Violations) != 0 {
		t.Fatalf("valid delivery produced violations: %v", validAudit.Violations)
	}
	if validAudit.PreloadProcedureChecks != 2*len(roster) {
		t.Fatalf("PreloadProcedureChecks = %d, want %d (turn-start + tool-event)", validAudit.PreloadProcedureChecks, 2*len(roster))
	}

	// Negative control 1: body link alone cannot satisfy missing host resource inventory.
	var missingInvAudit SkillSurfaceAudit
	missingInvBlock := "### Procedure: alpha\n\n" + bodies["alpha"]
	if _, ok := checkSkillProcedureBlock("missing-inv", skWithRes, bodies["alpha"], "", "", missingInvBlock, &missingInvAudit); ok || len(missingInvAudit.Violations) == 0 {
		t.Fatal("missing host inventory was masked by resource link inside body")
	}

	// Negative control 2: tool-event header identical to turn-start header fails even if trigger is omitted.
	var missingTrigAudit SkillSurfaceAudit
	turnStartHdr := "### Procedure: alpha\nreferences/guide.md\n\n"
	if _, ok := checkSkillProcedureBlock("missing-trig", skWithRes, bodies["alpha"], "secret_generate", turnStartHdr, turnStartHdr+bodies["alpha"], &missingTrigAudit); ok || len(missingTrigAudit.Violations) == 0 {
		t.Fatal("tool-event preload without trigger identity outside body was accepted")
	}

	// Negative control 3: expanded pointer leaking the procedure body fails.
	var expandedPtrAudit SkillSurfaceAudit
	if checkSkillPointerBlock("expanded-ptr", skWithRes, bodies["alpha"], "alpha: "+bodies["alpha"], &expandedPtrAudit) || len(expandedPtrAudit.Violations) == 0 {
		t.Fatal("expanded pointer disclosing procedure body was accepted")
	}

	// Negative control 4: duplicate skill name in discovery listing cannot substitute for another admitted skill.
	dupRoster := []skills.Skill{{Name: "alpha"}, {Name: "alpha"}}
	var dupAudit SkillSurfaceAudit
	verifySkillDiscoveryAndPreloads(t.Context(), nil, "dup", prompts.CoordinatorProfileID, withLoaded, dupRoster, bodies, &dupAudit)
	if len(dupAudit.Violations) == 0 {
		t.Fatal("duplicate discovery listing entry was not rejected")
	}
}

func checkRolePromotionCompleteness(role string, expected, observed map[string]bool) error {
	var missing []string
	for name := range expected {
		if !observed[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("%s partial loads missed eligible identities %v", role, missing)
	}
	return nil
}

func TestPartialLoadsCoverAllEligibleRoleIdentities(t *testing.T) {
	defer holdRecipients()()
	coordPairs, err := cachedCoordinatorPairs()
	contractcheck.FailErr(t, "cached coordinator pairs", err)
	workerPairs, err := cachedWorkerPairs()
	contractcheck.FailErr(t, "cached worker pairs", err)

	coordExpected := map[string]bool{}
	coordObserved := map[string]bool{}
	for _, p := range coordPairs {
		if p.state.PackOverlayID != "stock" {
			continue
		}
		if p.state.Loading == hoststate.LoadingFloorOnly && slices.Contains(p.auth.Offered, "request_tools") {
			if peers := p.auth.Reader.Requestable(); len(peers) >= 2 {
				for _, name := range peers {
					coordExpected[name] = true
				}
			}
		}
		if p.state.Loading == hoststate.LoadingPartlyLoaded && len(p.state.Loaded) == 1 {
			for tool := range p.state.Loaded {
				coordObserved[tool] = true
			}
		}
	}
	if len(coordExpected) == 0 {
		t.Fatal("derived 0 eligible coordinator partial-load identities")
	}
	contractcheck.FailErr(t, "coordinator promotion completeness", checkRolePromotionCompleteness("coordinator", coordExpected, coordObserved))

	workerExpected := map[string]bool{}
	workerObserved := map[string]bool{}
	for _, p := range workerPairs {
		if p.ws.Overlay.ID != "stock" {
			continue
		}
		if p.ws.Loading == hoststate.WorkerLoadingStickyOnly && slices.Contains(p.auth.Offered, "request_tools") {
			if peers := p.auth.Reader.Requestable(); len(peers) >= 2 {
				for _, name := range peers {
					workerExpected[name] = true
				}
			}
		}
		if p.ws.Loading == hoststate.WorkerLoadingPartlyLoaded && len(p.ws.Loaded) == 1 {
			for tool := range p.ws.Loaded {
				workerObserved[tool] = true
			}
		}
	}
	if len(workerExpected) == 0 {
		t.Fatal("derived 0 eligible worker partial-load identities")
	}
	contractcheck.FailErr(t, "worker promotion completeness", checkRolePromotionCompleteness("worker", workerExpected, workerObserved))

	// Negative control: dropping a non-first promotion must fail the completeness check.
	sortedExpected := sortedKeys(coordExpected)
	if len(sortedExpected) < 2 {
		t.Fatalf("need at least 2 eligible coordinator tools for non-first drop control, got %v", sortedExpected)
	}
	dropped := maps.Clone(coordObserved)
	delete(dropped, sortedExpected[1])
	if checkRolePromotionCompleteness("coordinator", coordExpected, dropped) == nil {
		t.Fatalf("completeness check accepted missing non-first promotion %s", sortedExpected[1])
	}
}

func TestSkillSchemaNarrowingAndIndependentPartControls(t *testing.T) {
	stock, err := LoadStock(t.Context())
	contractcheck.FailErr(t, "load stock", err)
	loaded, err := StockSkills(stock)
	contractcheck.FailErr(t, "load stock skills", err)

	// Missing required credential or host-resource skill must fail loudly.
	var emptyAudit SkillSurfaceAudit
	if err := verifyWarmColdSkillSchemaNarrowing(t.Context(), stock, nil, &emptyAudit); err == nil {
		t.Fatal("expected error when required skills are absent")
	}

	// Full stock narrowing must pass across both cache orders and all 4 field combinations.
	var audit SkillSurfaceAudit
	contractcheck.FailErr(t, "verify warm/cold schema narrowing", verifyWarmColdSkillSchemaNarrowing(t.Context(), stock, loaded, &audit))
	if len(audit.Violations) != 0 {
		t.Fatalf("stock warm/cold schema narrowing violations:\n%s", strings.Join(audit.Violations, "\n"))
	}
	if audit.WarmColdNarrowingChecks != 8 {
		t.Fatalf("WarmColdNarrowingChecks = %d, want 8", audit.WarmColdNarrowingChecks)
	}

	// A disallowed claim in a later bundled resource must be caught even with a clean body.
	reader, err := toolvocabtest.ReaderHolding(map[string]bool{"skills_read": true})
	contractcheck.FailErr(t, "build restricted reader", err)
	auth := hoststate.TurnAuthority{Reader: reader, Offered: []string{"skills_read"}, Digest: "restricted-part-control"}
	sr := SkillRender{
		Skill:     skills.Skill{Name: "synthetic-skill"},
		Reader:    "restricted-reader",
		State:     reader,
		Authority: auth,
		Parts: []Text{
			{Label: "synthetic-skill", Text: "Clean body with no unavailable tool claims.", Resource: false},
			{Label: "synthetic-skill/references/later.md", Text: "Call `secret_generate` directly to create a token.", Resource: true},
		},
	}
	var caught []string
	checkSkillParts(stock, sr, hoststate.NewRenderCache(), func(v string) {
		caught = append(caught, v)
	})
	if len(caught) == 0 {
		t.Fatal("disallowed claim in later resource part was not caught when body was clean")
	}
	if !slices.ContainsFunc(caught, func(v string) bool { return strings.Contains(v, "synthetic-skill/references/later.md") }) {
		t.Fatalf("violation did not name the failing resource part: %v", caught)
	}
}

func TestEditorActionRecipientBindingControls(t *testing.T) {
	defer holdRecipients()()
	stock, err := LoadStock(t.Context())
	contractcheck.FailErr(t, "load stock", err)
	view, err := catalogview.Build(t.Context(), configlayout.FindModuleRoot(), stock.Catalog)
	contractcheck.FailErr(t, "build catalog view", err)
	actions := view.Contributions.EditorActions()
	wReps, err := cachedWorkerPairs()
	contractcheck.FailErr(t, "cached worker pairs", err)

	// Valid control: stock worker reps satisfy every inspect and edit action
	// using the closed editorPromptVars input set.
	var validSum CartesianSummary
	contractcheck.FailErr(t, "valid editor action prompts", renderEditorActionsForReps(t.Context(), stock, actions, wReps, &validSum))
	if validSum.InjectAndGuidanceCount == 0 {
		t.Fatal("valid editor action prompts rendered 0 prompts")
	}

	// Negative control 1: undeclared template input outside closed editorPromptVars must fail.
	if _, err := renderEditorPromptSource(t.Context(), "editor/undeclared", "Rule: {{ finding_rule }}", closedEditorPromptVars()); err == nil {
		t.Fatal("undeclared editor prompt input was accepted")
	}

	// Negative control 2: drop editor_file reps while keeping implement writers.
	withoutEditorFile := slices.DeleteFunc(slices.Clone(wReps), func(rep workerRep) bool {
		return rep.ws.ToolProfile == "editor_file"
	})
	var missingEditSum CartesianSummary
	if err := renderEditorActionsForReps(t.Context(), stock, actions, withoutEditorFile, &missingEditSum); err == nil {
		t.Fatal("missing editor_file recipient was accepted by an unrelated writer")
	}

	// Negative control 3: drop explore_readonly reps.
	withoutExplore := slices.DeleteFunc(slices.Clone(wReps), func(rep workerRep) bool {
		return rep.ws.ToolProfile == "explore_readonly"
	})
	var missingInspectSum CartesianSummary
	if err := renderEditorActionsForReps(t.Context(), stock, actions, withoutExplore, &missingInspectSum); err == nil {
		t.Fatal("missing explore_readonly recipient was accepted")
	}
}

func TestOverlayCacheDistinguishesSameNameReplacements(t *testing.T) {
	makeSkill := func(body, resText, desc string) skills.Skill {
		sk := skills.Skill{
			Name:        "same-name-skill",
			Description: desc,
			PackID:      "painted-wolf/platform",
			UnitID:      "skills/same-name-skill",
			Dir:         "skills/same-name-skill",
			Body:        body,
			Resources:   []string{"references/detail.md"},
		}
		fsys := fstest.MapFS{
			"skills/same-name-skill/references/detail.md": &fstest.MapFile{Data: []byte(resText)},
		}
		sk.BindResources(fsys, "skills/same-name-skill", skills.DiscoverBundledResources(fsys, "skills/same-name-skill"), "")
		return sk
	}

	skA := makeSkill("Body A {% if has_git %}git{% endif %}", "Resource A {% if has_git %}git{% endif %}", "Desc A")
	skB := makeSkill("Body B {% if has_git %}git{% endif %}", "Resource B {% if has_git %}git{% endif %}", "Desc A")
	vars := map[string]any{"has_git": true}

	// Bidirectional same-name body and resource replacement through a shared RenderCache.
	for _, order := range [][]struct {
		rev  string
		sk   skills.Skill
		body string
		res  string
	}{
		{
			{rev: "rev-a", sk: skA, body: "Body A git", res: "Resource A git"},
			{rev: "rev-b", sk: skB, body: "Body B git", res: "Resource B git"},
		},
		{
			{rev: "rev-b", sk: skB, body: "Body B git", res: "Resource B git"},
			{rev: "rev-a", sk: skA, body: "Body A git", res: "Resource A git"},
		},
	} {
		cache := hoststate.NewRenderCache()
		for _, step := range order {
			parts, err := renderSkillCached(t.Context(), cache, step.rev, step.sk, vars)
			contractcheck.FailErr(t, "render "+step.rev, err)
			if len(parts) != 2 || parts[0].Text != step.body || parts[1].Text != step.res {
				t.Fatalf("%s rendered %+v, want body=%q res=%q", step.rev, parts, step.body, step.res)
			}
		}
	}

	// Negative control: sharing the same catalog revision across two different same-name bodies collides.
	sharedRevCache := hoststate.NewRenderCache()
	partsA, err := renderSkillCached(t.Context(), sharedRevCache, "same-rev", skA, vars)
	contractcheck.FailErr(t, "render shared rev A", err)
	partsB, err := renderSkillCached(t.Context(), sharedRevCache, "same-rev", skB, vars)
	contractcheck.FailErr(t, "render shared rev B", err)
	if partsA[0].Text != partsB[0].Text {
		t.Fatalf("expected shared revision cache key to collide for negative control, got %q vs %q", partsA[0].Text, partsB[0].Text)
	}

	// Description-only replacement must produce a distinct skillsKey.
	skDescB := makeSkill(skA.Body, "Resource A {% if has_git %}git{% endif %}", "Desc B")
	if skillsKey([]skills.Skill{skA}) == skillsKey([]skills.Skill{skDescB}) {
		t.Fatal("description-only replacement produced identical skillsKey")
	}
}
