package profiles

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	skilltools "github.com/lycaon/lycaon/internal/tools/native/skills"
	"github.com/lycaon/lycaon/internal/toolvocab"
)

const (
	traceSkill         = "trace-a-system-invariant"
	investigationSkill = "investigate-code-relationships"
	callersResource    = "references/callers.md"
)

func relationshipFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/relationships/" + name)
	testutil.FailErr(t, "load skill fixture", err)
	return string(data)
}

// Stage mutually exclusive stock-catalog candidates using the same reference
// bytes. No production extension or user skill participates in this study.
func stagedRelationships(t *testing.T, owner string) *extpacks.EffectiveCatalog {
	t.Helper()
	if owner != "" {
		dir := config.Platform.Join("skills", owner)
		entry := dir.Join("SKILL.md")
		var body string
		switch owner {
		case traceSkill:
			base, err := config.Read(entry)
			testutil.FailErr(t, "read trace procedure", err)
			body = string(base) + relationshipFixture(t, "pointer.md")
		case investigationSkill:
			body = relationshipFixture(t, "SKILL.md")
		default:
			t.Fatalf("unknown owner %q", owner)
		}
		configtest.Overlay(t, map[config.Rel]string{entry: body, dir.Join(callersResource): relationshipFixture(t, "callers.md")})
	}
	packs, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "inventory study pack", err)
	return extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: packs, Desired: extpacks.EmptyDesired()})
}

func skillCosts(t *testing.T, role, stage, body string) {
	t.Helper()
	for _, encoding := range []string{"o200k_base", "cl100k_base"} {
		counter, err := tokenest.NewCounter(encoding)
		testutil.FailErr(t, "initialize tokenizer", err)
		n, err := counter.Count(body)
		testutil.FailErr(t, "count delivered content", err)
		t.Logf("recipient=%s stage=%s tokenizer=%s tokens=%d bytes=%d sha256=%x", role, stage, encoding, n, len(body), sha256.Sum256([]byte(body)))
	}
}

func relationshipRoster(t *testing.T, eff *extpacks.EffectiveCatalog, reader prompts.Reader, selector skills.Selector, machine hostresources.Snapshot, reach hostresources.Reach) []skills.Skill {
	t.Helper()
	loaded, diags := extpacks.LoadEffectiveSkills(eff)
	if len(diags) != 0 {
		t.Fatalf("stock skill errors: %v", diags)
	}
	gated, _ := applySkillHostResources(t.Context(), loaded, nil, machine, reach)
	return slices.DeleteFunc(slices.Clone(selector.Select(gated)), func(sk skills.Skill) bool { return !toolvocab.SkillToolsOfferedForReader(sk, reader) })
}

func relationshipRead(t *testing.T, role string, roster []skills.Skill, reader prompts.Reader, skill, resource string, expected bool) string {
	t.Helper()
	vars, err := prompts.SkillVars(reader)
	testutil.FailErr(t, "recipient template variables", err)
	tool := skilltools.SkillsReadTool{
		Skills:       func(context.Context, tools.ToolContext) []skills.Skill { return roster },
		TemplateVars: func(context.Context, tools.ToolContext) map[string]any { return maps.Clone(vars) },
	}
	output := &tools.ToolInvocationOut{}
	text, err := tool.Run(t.Context(), map[string]any{"need": skill, "resource": resource}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "skill-study", Agent: role},
		Effects:  tools.InvocationEffects{Out: output},
	})
	if !expected {
		if err == nil || output.Skill != nil || text != "" {
			t.Fatalf("unavailable resource %q on %s produced a load", resource, skill)
		}
		return ""
	}
	testutil.FailErr(t, "open "+skill+"/"+resource, err)
	if output.Skill == nil || output.Skill.Name != skill || output.Skill.PackID != "painted-wolf/platform" || output.Skill.Project || output.Skill.Instructions == "" {
		t.Fatalf("missing or wrong stock activation for %s", skill)
	}
	if resource == "" && !slices.Contains(output.Skill.Resources, callersResource) {
		t.Fatalf("entry point %s does not expose its reference", skill)
	}
	skillCosts(t, role, skill+"/"+resource, text)
	return output.Skill.Instructions
}

func TestRelationshipSkillRoutes(t *testing.T) {
	signatures := map[string]map[string]string{}
	delivered := map[string]string{}
	for _, owner := range []string{"", traceSkill, investigationSkill} {
		t.Run("owner="+owner, func(t *testing.T) {
			eff := stagedRelationships(t, owner)
			agents, err := agentdef.LoadEffectiveWithCatalog(eff)
			testutil.FailErr(t, "load installed selectors", err)
			exercised := map[string]bool{}
			for _, agent := range agents {
				reader, err := prompts.DeclaredReader(eff, agent.ToolProfile)
				testutil.FailErr(t, "declared skill reader", err)
				role := agent.ID
				roster := relationshipRoster(t, eff, reader, agent.Skills, hostresources.Snapshot{}, hostresources.Reach{})
				sig := map[string]string{}
				var candidates []string
				for _, sk := range roster {
					candidate := turnload.SkillCandidate(sk)
					candidates = append(candidates, candidate)
					if sk.Metadata[skillHostResourcesMetadata] != "" || sk.UserProvided {
						t.Fatalf("%s escaped machine gate", sk.Name)
					}
					sig[sk.Name] = candidate
				}
				if role == "coordinator" {
					checkUnrankedLookups(t, roster)
				}
				skillCosts(t, role, "selector-input", strings.Join(candidates, "\n"))
				if owner == "" {
					signatures[role] = sig
					if _, ok := sig[investigationSkill]; ok {
						t.Fatal("trial leaked into stock")
					}
				} else {
					old := maps.Clone(sig)
					delete(old, investigationSkill)
					if !maps.Equal(signatures[role], old) {
						t.Fatalf("%s lost or altered a stock candidate", role)
					}
				}
				if _, ok := sig[investigationSkill]; ok && (owner != investigationSkill || !agent.Skills.Includes(investigationSkill)) {
					t.Fatalf("new procedure escaped %s selector", role)
				}
				for _, skill := range []string{traceSkill, investigationSkill} {
					_, available := sig[skill]
					if !available || owner != skill {
						relationshipRead(t, role, roster, reader, skill, callersResource, false)
						continue
					}
					exercised[role] = true
					relationshipRead(t, role, roster, reader, skill, "", true)
					body := relationshipRead(t, role, roster, reader, skill, callersResource, true)
					repeat := relationshipRead(t, role, roster, reader, skill, callersResource, true)
					if body != repeat || delivered[role] != "" && delivered[role] != body {
						t.Fatalf("reference drift across owners or reads for %s", role)
					}
					delivered[role] = body
				}
				t.Logf("recipient=%s owner=%q selector=%+v eligible=%d loaded=%t", role, owner, agent.Skills, len(roster), exercised[role])
			}
			if owner != "" && !exercised["coordinator"] {
				t.Fatal("coordinator could not open trial reference")
			}
			if owner == traceSkill && (!exercised["skeptic"] || !exercised["code-reviewer"]) {
				t.Fatal("existing review procedures lost their declared reference")
			}
			checkDatabaseSkillBoundary(t, eff, owner)
		})
	}
}

func checkDatabaseSkillBoundary(t *testing.T, eff *extpacks.EffectiveCatalog, owner string) {
	t.Helper()
	for _, device := range []string{"sqlite", "postgresql-cli"} {
		for _, access := range []hostresources.Access{hostresources.AccessAllow, hostresources.AccessDeny} {
			for _, ask := range []bool{true, false} {
				role := fmt.Sprintf("ask=%v/%s/%s", ask, device, access)
				reach := hostresources.Reach{Surfaces: []hostresources.ExecutionSurface{hostresources.SurfaceProcessExec}}
				effects := toolcontract.AllCommandEffects()
				if ask {
					reach = hostresources.Reach{}
					var err error
					effects, err = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
					testutil.FailErr(t, "read-only effects", err)
				}
				reader := makeProfileReader(t, eff, "study", []string{"command", "python", "skills_read"}, effects)
				machine := hostresources.Snapshot{Resources: []hostresources.State{hostResourceState(device, access)}}
				roster := relationshipRoster(t, eff, reader, skills.Selector{All: true}, machine, reach)
				ordinary := turnload.ExactSkill("inspect-a-database", roster) != ""
				if ordinary != (access == hostresources.AccessAllow && !ask) {
					t.Errorf("device route %s eligible=%v", role, ordinary)
				}
				if owner != "" {
					relationshipRead(t, role, roster, reader, owner, callersResource, true)
					relationshipRead(t, role, skills.Selector{}.Select(roster), reader, owner, callersResource, false)
				}
			}
		}
	}
}

type relationshipTask struct{ category, need string }

func relationshipTasks(t *testing.T) []relationshipTask {
	t.Helper()
	var tasks []relationshipTask
	for line := range strings.SplitSeq(strings.TrimSpace(relationshipFixture(t, "tasks.tsv")), "\n") {
		category, need, ok := strings.Cut(line, "\t")
		if !ok || category == "" || need == "" {
			t.Fatalf("invalid study task %q", category)
		}
		tasks = append(tasks, relationshipTask{category, need})
	}
	return tasks
}

// An unavailable ranker must never turn the study tasks into keyword routes.
// Exact reads, including established procedures, keep their normal precedence.
func checkUnrankedLookups(t *testing.T, roster []skills.Skill) {
	t.Helper()
	catalog, err := turnload.LoadCatalog()
	testutil.FailErr(t, "installed decision thresholds", err)
	for _, task := range relationshipTasks(t) {
		out := turnload.LookupSkills(t.Context(), decide.Absent{}, catalog.Lookup, task.need, roster)
		if !out.Failure.RequiresFullCatalog() || len(out.Names()) != 0 {
			t.Errorf("unranked %s returned %v failure=%s", task.category, out.Names(), out.Failure)
		}
	}
	for _, sk := range roster {
		out := turnload.LookupSkills(t.Context(), decide.Absent{}, catalog.Lookup, sk.Name, roster)
		if out.Exact != sk.Name || out.Ranked != nil || out.Abstained {
			t.Errorf("unranked explicit lookup %s returned %v", sk.Name, out.Names())
		}
	}
}
