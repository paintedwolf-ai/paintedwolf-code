package promptrender

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const surfaceFile = "lycaon/config/packs/painted-wolf/platform/host/coordinator-surfaces.yaml"

// Family compares declared prompt inputs with the catalog that serves them.
var Family = invariants.Family{Name: "prompt-render", Invariants: []invariants.Invariant{
	{Name: "templates-render-no-host-paths", Claim: "Template output expressions must exclude host paths outside the documented display path.", Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs/painted-wolf/platform/guidance")}, Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "config/packs/painted-wolf/platform/guidance/curator/user.md: c.path", Reason: "the curator uses a display path for evidence"},
	}, Check: templatesRenderNoHostPaths},
	{Name: "reject-copy-names-only-schema-fields", Claim: "Static rejection cards must refer to accepted schema fields.", Anchors: []invariants.Anchor{invariants.Func("internal/guidance", "NewStaticRejectFormatter")}, Check: rejectFields},
	{Name: "phase-exits-are-callable-on-their-surface", Claim: "Every manifest phase exit channel must be present in its surface plan.", Anchors: []invariants.Anchor{invariants.Func("internal/workflow/definition", "ResolveSurfaceBinding")}, Check: phaseExits},
	{Name: "coordinator-modes-have-shipped-templates", Claim: "Every mode selected by a coordinator surface must have a shipped template.", Anchors: []invariants.Anchor{invariants.File(surfaceFile)},
		Exempt: []invariants.Exemption{{Call: "check", Finding: "violation", Key: surfacecatalog.NoFolderAllowlistID, Reason: "the rootless filter has no mode of its own"}}, Check: surfaceModes},
	{Name: "packs-name-no-literal-database-namespace", Claim: "Pack templates, policies, next-steps, and tool descriptions must not hardcode literal $db outside fact-setting examples.", Anchors: []invariants.Anchor{invariants.Dir("lycaon/config/packs")}, Check: packsNoLiteralDB},
}}

func stock(r *invariants.Run) *Stock {
	return invariants.Part(r.Corpus, "stock prompt catalog", func() (*Stock, error) { return LoadStock(context.Background()) })
}

func surfaceModes(r *invariants.Run) {
	var rows map[string]surfacecatalog.Surface
	r.Must(yaml.Unmarshal(r.Bytes(surfaceFile), &rows))
	checked := 0
	for id, row := range rows {
		checked++
		ref := surface.ModeTemplateRef(row.ModeRef)
		if _, ok := prompts.TemplateUnitID(stock(r).Catalog, ref); !ok {
			site := invariants.YAML(r, surfaceFile).Child(r, id)
			r.ReportInput(snib.InputSite{File: surfaceFile, Line: site.Node.Line, Key: id}, invariants.ID{Call: "check", Finding: "violation", Key: id}, "surface %s selects missing template %s", id, ref)
		}
	}
	r.Expect(checked, "coordinator mode templates")
}

func rejectFields(r *invariants.Run) {
	s := stock(r)
	schemaOf := func(tool string) (map[string]any, bool) {
		meta, ok := s.Schemas.ToolMeta(tool)
		return meta.ArgsSchema, ok
	}
	checked := 0
	for code, entry := range invariants.HintConfig(r.Corpus).HintCodes {
		if !slices.ContainsFunc(entry.Tools, func(tool string) bool { _, ok := schemaOf(strings.TrimSpace(tool)); return ok }) {
			continue
		}
		checked++
		text := strings.Join([]string{entry.What, entry.Cause, entry.Why, entry.Fix, entry.Instead}, "\n")
		for _, claim := range toolvocabtest.UnacceptedArgs(s.Names, text, schemaOf) {
			r.ReportInput(invariants.HintSite(r, code), invariants.ID{Call: "check", Finding: "violation", Key: invariants.HintSite(r, code).Key}, "%s gives %s argument %q, which its schema does not accept", code, claim.Tool, claim.Arg)
		}
	}
	r.Expect(checked, "rejection cards with a tool selector")
}

func phaseExits(r *invariants.Run) {
	addressable := map[string][]string{}
	if raw := r.Bytes(surfaceFile); len(raw) > 0 {
		var rows map[string]surfacecatalog.Surface
		r.Must(yaml.Unmarshal(raw, &rows))
		for id, row := range rows {
			addressable[id] = append(row.FloorTools(), row.LoadableTools()...)
		}
	} else {
		plans, err := surface.CompileToolPlans(1)
		r.Must(err)
		for id, plan := range plans {
			addressable[id] = plan.AddressableNames()
		}
	}
	checked := 0
	catalogload.EachResolvedWorkflow(r, func(site snib.InputSite, m workflowdef.Manifest) {
		for _, phase := range m.PhaseDefs {
			id := strings.TrimSpace(phase.CoordinatorSurface)
			if id == "" {
				binding, err := workflowdef.ResolveSurfaceBinding(m, phase.ID, m.ID)
				r.Must(err)
				id = strings.TrimSpace(binding.CoordinatorSurface)
			}
			tools, ok := addressable[id]
			if !ok {
				continue
			}
			checked++
			for _, channel := range phaseExitChannels(m, phase) {
				if !slices.Contains(tools, channel.tool) {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s phase %s needs %s (%s), which %s does not offer", site.Key, phase.ID, channel.tool, channel.why, id)
				}
			}
		}
	})
	r.Expect(checked, "workflow phases bound to a surface")
}

// KickFixture is event data with every field a kick reads.
func KickFixture() map[string]any {
	return map[string]any{
		"batch_phase":                       "integrate",
		"topology_output":                   "Recon pack: 3 risks surfaced.",
		"evidence_digest":                   "## Evidence digest (curated)\n[grep#1] main.go:1 — package main\nselected/total: 1/1",
		"options_criterion":                 "Prefer minimal long-term surface area.",
		"pending_overlay_jobs":              []string{"job-a", "job-b"},
		"partial_worker_jobs":               []string{"job-partial"},
		"promoted_paths":                    []string{"lycaon/internal/x.go", "lycaon/internal/y.go"},
		"completed_ago":                     "2m ago",
		"scan_id":                           "scan-1234",
		"scanner_id":                        "fixture-scanner",
		"introduced_by_edits_count":         1,
		"introduced_by_edits":               []map[string]any{{"level": "high", "rule_id": "fixture-rule", "path": "main.go", "line": 4, "message": "fixture finding"}},
		"introduced_by_edits_omitted_count": 1,
		"newly_recorded_count":              1,
		"newly_recorded":                    []map[string]any{{"level": "medium", "rule_id": "fixture-prior", "path": "prior.go", "line": 6, "message": "prior finding"}},
		"newly_recorded_omitted_count":      1,
		"fixed_by_edits_count":              1,
		"fixed_by_edits":                    []map[string]any{{"level": "high", "rule_id": "fixture-rule", "path": "fixed.go", "line": 8}},
		"fixed_by_edits_omitted_count":      1,
		"cleared_count":                     1,
		"cleared":                           []map[string]any{{"level": "low", "rule_id": "fixture-cleared", "path": "old.go", "line": 9}},
		"cleared_omitted_count":             1,
		"batches":                           6,
		"tools":                             []string{"command"},
		"scan_status":                       "complete",
		"scan_categories":                   "sast, secret",
		"scan_findings_count":               7,
		"failed_leaves":                     []string{"hitl_consulted:intake"},
		"watch_handle":                      "w_fixture",
		"watch_unread":                      2,
		"gate_obligations": []map[string]any{{
			"id":      "hitl_consulted:intake",
			"purpose": "Plan intake is freeform must-consult.",
			"satisfy": []string{"Ask the user with task-appropriate questions when no host card is pending."},
		}},
	}
}

// CoordinatorReader is the coordinator's reader on one surface.
func CoordinatorReader(stock *Stock, surfaceID string, roots int) (prompts.Reader, error) {
	plan, err := prompts.CompileSurfacePlan(surfaceID, roots)
	if err != nil {
		return prompts.Reader{}, err
	}
	return prompts.NewReader(prompts.HostFacts{
		Profiles:    sandbox.ProfilesFor(stock.Profiles, roots > 0),
		RootCount:   roots,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   (plan).ImmediateNames(),
	})
}

// mutationMention matches a file-mutating command form named as a call.
var mutationMention = regexp.MustCompile("`(?:write|tee|sed -i|yq -i)(?:`|\\(|\\s|$)")

var (
	hostPathVar      = regexp.MustCompile(`\b(?:project_dir|session_scratch_dir|worker_workspace_path|(?:r|c|root|new_primary|active_root)\.path|c\.old_path)\b`)
	templateOutput   = regexp.MustCompile(`\{\{([^}]*)\}\}`)
	coordinatorKicks = regexp.MustCompile(`^config/packs/painted-wolf/platform/guidance/coordinator-[^/]*\.md$`)
)

// No config template renders a host absolute path: workspace roots, scratch
// and worker workspaces are addressed by @label.
func templatesRenderNoHostPaths(r *invariants.Run) {
	for _, f := range r.Tree("lycaon/config", ".md") {
		rel := "config/" + f.Rel
		text := f.Text()
		for _, m := range templateOutput.FindAllStringSubmatchIndex(text, -1) {
			expr := strings.TrimSpace(text[m[2]:m[3]])
			hit := hostPathVar.FindString(expr)
			if hit == "" && expr == "path" && coordinatorKicks.MatchString(rel) {
				hit = expr
			}
			if hit != "" {
				r.ReportInput(invariants.TextSite("lycaon/"+rel, text, m[0], rel+": "+hit), invariants.ID{Call: "check", Finding: "violation", Key: rel + ": " + hit}, "%s renders a host path: {{%s}}", rel, expr)
			}
		}
	}
}

var literalDBRef = regexp.MustCompile(`\$db\b`)

// packsNoLiteralDB enforces that no pack template, policy copy, next-step,
// schema description, or host catalog hardcodes literal "$db" outside
// fact-setting examples (x-paintedwolf-scenarios in policy YAML, and
// sample_values / example blocks in command-language-v1 JSON).
func packsNoLiteralDB(r *invariants.Run) {
	checked := 0
	for _, f := range r.Tree("lycaon/config/packs") {
		var ext string
		switch {
		case strings.HasSuffix(f.Rel, ".md"):
			ext = ".md"
		case strings.HasSuffix(f.Rel, ".yaml"):
			ext = ".yaml"
		case strings.HasSuffix(f.Rel, ".json"):
			ext = ".json"
		default:
			continue
		}
		checked++
		text := f.Text()
		lines := strings.Split(text, "\n")
		inScenarios := false
		inJSONExample := false
		jsonDepth := 0
		for i, line := range lines {
			if ext == ".yaml" && strings.HasPrefix(line, "x-paintedwolf-scenarios:") {
				inScenarios = true
			}
			if inScenarios {
				continue
			}
			if ext == ".json" {
				trimmed := strings.TrimSpace(line)
				if !inJSONExample && (strings.HasPrefix(trimmed, `"sample_values":`) || strings.HasPrefix(trimmed, `"example":`)) {
					inJSONExample = true
					jsonDepth = strings.Count(line, "{") + strings.Count(line, "[") - strings.Count(line, "}") - strings.Count(line, "]")
					if jsonDepth <= 0 {
						inJSONExample = false
					}
					continue
				}
				if inJSONExample {
					jsonDepth += strings.Count(line, "{") + strings.Count(line, "[") - strings.Count(line, "}") - strings.Count(line, "]")
					if jsonDepth <= 0 {
						inJSONExample = false
					}
					continue
				}
			}
			if loc := literalDBRef.FindStringIndex(line); loc != nil {
				rel := "config/packs/" + f.Rel
				r.ReportInput(snib.InputSite{File: "lycaon/" + rel, Line: i + 1, Key: rel}, invariants.ID{Call: "check", Finding: "violation", Key: rel},
					"%s hardcodes literal $db; take database addresses from host facts", rel)
			}
		}
	}
	r.Expect(checked, "pack files checked for literal $db")
}

type exitChannel struct{ tool, why string }

func phaseExitChannels(m workflowdef.Manifest, phase workflowdef.PhaseDef) []exitChannel {
	if phase.Terminal {
		return nil
	}
	var out []exitChannel
	if workflowdef.EffectiveAdvancePolicy(m, phase) == api.AdvanceWhenGateMetCoordinator {
		out = append(out, exitChannel{"command", "advance.when_gate_met: coordinator"})
	}
	if phase.ReviewLoop != nil {
		out = append(out, exitChannel{"command", "review_loop verdict"})
	}
	if slices.ContainsFunc(phase.Gates, func(g string) bool { return strings.HasPrefix(g, "hitl_consulted") }) {
		out = append(out, exitChannel{"command", "a hitl_consulted gate"})
	}
	for _, tr := range phase.Transitions {
		if slices.Contains(tr.Actors, workflowdef.TransitionActorCoordinator) {
			out = append(out, exitChannel{"command", "coordinator transition " + tr.ID})
		}
	}
	return out
}
