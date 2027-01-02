package skills_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	skilltools "github.com/lycaon/lycaon/internal/tools/native/skills"
	"github.com/lycaon/lycaon/pkg/api"
)

func testPolicyVars(context.Context, tools.ToolContext) (map[string]any, error) {
	return spawn.PolicyTemplateVars(), nil
}

func TestSkillsReadHappyPath(t *testing.T) {
	body := "# Guide\n\nDo the thing.\n"
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{
				Name: "verify-a-change",
				Body: body,
				Dir:  "/abs/skills/verify-a-change",
				Resources: []string{
					"references/FORMAT.md",
					"scripts/check.sh",
				},
			}}, nil
		},
	}
	got, err := tool.Run(context.Background(), map[string]any{"need": "verify-a-change"}, tools.ToolContext{})
	testutil.FailErr(t, "tool.Run failed", err)
	want := "Skill: verify-a-change\n\n" + body + "\nSkill directory: /abs/skills/verify-a-change\nFiles: references/FORMAT.md, scripts/check.sh\n"
	if got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestSkillsReadRequiresNeed(t *testing.T) {
	tool := &skilltools.SkillsReadTool{Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
		return []skills.Skill{{Name: "verify-a-change"}}, nil
	}}
	if _, err := tool.Run(context.Background(), map[string]any{}, tools.ToolContext{}); err == nil {
		t.Fatal("missing need must reject")
	}
	if _, err := tool.Run(context.Background(), map[string]any{"resource": "references/x.md"}, tools.ToolContext{}); err == nil {
		t.Fatal("resource without need must reject")
	}
}

func TestSkillsReadResourceEnvelope(t *testing.T) {
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{
				{Name: "empty", Body: "body\n", Dir: "/d/empty"},
				{Name: "overflow", Body: "body\n", Dir: "/d/overflow",
					Resources: []string{"a.md", "b.md"}, ResourcesOmitted: 3},
			}, nil
		},
	}
	empty, err := tool.Run(context.Background(), map[string]any{"need": "empty"}, tools.ToolContext{})
	testutil.FailErr(t, "tool.Run failed", err)
	if strings.Contains(empty, "Files:") {
		t.Fatalf("empty resources must omit Files line: %q", empty)
	}
	overflow, err := tool.Run(context.Background(), map[string]any{"need": "overflow"}, tools.ToolContext{})
	testutil.FailErr(t, "tool.Run failed", err)
	if !strings.Contains(overflow, "Files: a.md, b.md (+3 more)\n") {
		t.Fatalf("overflow envelope = %q", overflow)
	}
}

func TestSkillsReadResourceTemplateBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		project  bool
		resource string
		want     string
	}{
		{name: "pack reference renders", resource: "references/guide.md", want: "budget 7, mode bounded"},
		{name: "pack markdown outside references stays literal", resource: "docs/notes.md", want: "budget {{ test_budget }}, mode {{ configuration.mode }}"},
		{name: "literal project reference", project: true, resource: "references/guide.md", want: "budget {{ test_budget }}, mode {{ configuration.mode }}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resourceFS := fstest.MapFS{
				"references/guide.md": {Data: []byte("budget {{ test_budget }}, mode {{ configuration.mode }}")},
				"docs/notes.md":       {Data: []byte("budget {{ test_budget }}, mode {{ configuration.mode }}")},
			}
			sk := skills.Skill{Name: "example", PackID: "example/pack", Project: tc.project}
			sk.BindResources(resourceFS, ".", skills.DiscoverBundledResources(resourceFS, "."), "")
			tool := &skilltools.SkillsReadTool{
				Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) { return []skills.Skill{sk}, nil },
				TemplateVars: func(context.Context, tools.ToolContext) (map[string]any, error) {
					return map[string]any{"test_budget": 7}, nil
				},
				PackConfiguration: func(context.Context, tools.ToolContext, string) map[string]any {
					return map[string]any{"mode": "bounded"}
				},
			}
			out := &tools.ToolInvocationOut{}
			got, err := tool.Run(t.Context(), map[string]any{"need": "example", "resource": tc.resource}, tools.ToolContext{
				Effects: tools.InvocationEffects{Out: out},
			})
			testutil.FailErr(t, "read reference", err)
			if got != "Skill resource: example/"+tc.resource+"\n\n"+tc.want+"\n" || out.Skill == nil || out.Skill.Instructions != tc.want {
				t.Fatalf("resource output = %q; projection = %#v", got, out.Skill)
			}
		})
	}
}

// A file that one skill lists names that skill, whatever the need says. With
// several, the need chooses among them alone.
func TestSkillsReadFindsTheSkillByTheFileItLists(t *testing.T) {
	skill := func(name string, files ...string) skills.Skill {
		resourceFS := fstest.MapFS{}
		for _, file := range files {
			resourceFS[file] = &fstest.MapFile{Data: []byte(name + " " + file)}
		}
		sk := skills.Skill{Name: name, Body: "body\n"}
		sk.BindResources(resourceFS, ".", skills.DiscoverBundledResources(resourceFS, "."), "")
		return sk
	}
	catalog := []skills.Skill{
		skill("unrelated"),
		skill("write-letters", "references/letters.md", "references/example.md"),
		skill("write-tables", "references/tables.md", "references/example.md"),
	}
	for _, tc := range []struct {
		name, resource, want string
		ranked               []string
	}{
		{"one skill lists it", "references/tables.md", "write-tables/references/tables.md", []string{"write-tables"}},
		{"path is cleaned", "./references/tables.md", "write-tables/references/tables.md", []string{"write-tables"}},
		{"several list it", "references/example.md", "write-letters/references/example.md", []string{"write-letters", "write-tables"}},
		{"none lists it", "references/other.md", "", []string{"unrelated", "write-letters", "write-tables"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ranked []string
			tool := &skilltools.SkillsReadTool{
				TemplateVars: testPolicyVars,
				Skills:       func(context.Context, tools.ToolContext) ([]skills.Skill, error) { return catalog, nil },
				Lookup: func(_ context.Context, _ tools.ToolContext, _ string, roster []skills.Skill) turnload.LookupOutcome {
					for _, sk := range roster {
						ranked = append(ranked, sk.Name)
					}
					return turnload.LookupOutcome{Ranked: &turnload.SkillRank{Name: ranked[0], Score: 1}}
				},
			}
			got, err := tool.Run(t.Context(), map[string]any{"need": "put the monthly numbers on one page", "resource": tc.resource}, tools.ToolContext{})
			if !reflect.DeepEqual(ranked, tc.ranked) {
				t.Errorf("chosen among %v, want %v", ranked, tc.ranked)
			}
			if tc.want == "" {
				var reject *toolrejection.ToolReject
				if !errors.As(err, &reject) || reject.Code != policycode.SkillResourceUnknown {
					t.Fatalf("out=%q err=%v, want SKILL_RESOURCE_UNKNOWN", got, err)
				}
				return
			}
			testutil.FailErr(t, "read the listed file", err)
			if !strings.HasPrefix(got, "Skill resource: "+tc.want) {
				t.Errorf("got %q, want the file of %s", got, tc.want)
			}
		})
	}
}

func TestSkillsReadProjectSkillRemainsLiteral(t *testing.T) {
	const body = "body {{ max_in_flight }} {% if profile_has_command %}cmd{% endif %}"
	const reference = "reference {{ max_in_flight }} {% if profile_has_command %}cmd{% endif %}"
	resourceFS := fstest.MapFS{"references/notes.md": {Data: []byte(reference)}}
	sk := skills.Skill{Name: "project-flow", Project: true, Body: body}
	sk.BindResources(resourceFS, ".", skills.DiscoverBundledResources(resourceFS, "."), "")
	tool := &skilltools.SkillsReadTool{
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) { return []skills.Skill{sk}, nil },
		TemplateVars: func(context.Context, tools.ToolContext) (map[string]any, error) {
			return map[string]any{"max_in_flight": 4}, nil
		},
		PackConfiguration: func(context.Context, tools.ToolContext, string) map[string]any {
			return map[string]any{"mode": "bounded"}
		},
	}
	got, err := tool.Run(t.Context(), map[string]any{"need": "project-flow"}, tools.ToolContext{})
	testutil.FailErr(t, "read project skill", err)
	if !strings.Contains(got, body) {
		t.Fatalf("project skill body was evaluated:\n%s", got)
	}
	out := &tools.ToolInvocationOut{}
	got, err = tool.Run(t.Context(), map[string]any{"need": "project-flow", "resource": "references/notes.md"}, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: out},
	})
	testutil.FailErr(t, "read project reference", err)
	if !strings.Contains(got, reference) {
		t.Fatalf("project skill reference was evaluated:\n%s", got)
	}
}

func TestSkillsReadReturnsListedResource(t *testing.T) {
	resourceFS := fstest.MapFS{
		"references/guide.md": {Data: []byte("# Guide\n\nFollow this.\n")},
	}
	sk := skills.Skill{Name: "example", Body: "instructions\n"}
	sk.BindResources(resourceFS, ".", skills.DiscoverBundledResources(resourceFS, "."), "")
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{sk}, nil
		},
	}
	got, err := tool.Run(context.Background(), map[string]any{
		"need": "example", "resource": "references/guide.md",
	}, tools.ToolContext{})
	testutil.FailErr(t, "resource read", err)
	if got != "Skill resource: example/references/guide.md\n\n# Guide\n\nFollow this.\n" {
		t.Fatalf("resource envelope = %q", got)
	}
	_, err = tool.Run(context.Background(), map[string]any{
		"need": "example", "resource": "../outside.md",
	}, tools.ToolContext{})
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.SkillResourceUnknown {
		t.Fatalf("invalid resource err = %v", err)
	}
}

// Skill card fields come from the catalog stamp, not from re-parsing the envelope.
func TestSkillsReadStampsSkillProjection(t *testing.T) {
	sk := skills.Skill{
		Name:             "verify-a-change",
		Description:      "Run the scoped checks before handoff.",
		Body:             "# Verify\n\nRun the scoped checks.\n",
		Dir:              "/abs/skills/verify-a-change",
		Resources:        []string{"references/FORMAT.md"},
		ResourcesOmitted: 2,
		Project:          true,
		PackID:           "painted-wolf/platform",
		License:          "Apache-2.0",
		Compatibility:    "any",
		AllowedTools:     "read, grep",
	}
	tool := &skilltools.SkillsReadTool{
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{sk}, nil
		},
	}
	out := &tools.ToolInvocationOut{}
	_, err := tool.Run(
		context.Background(),
		map[string]any{"need": "verify-a-change"},
		tools.ToolContext{
			Effects: tools.InvocationEffects{Out: out},
		},
	)
	testutil.FailErr(t, "tool.Run failed", err)
	got := out.Skill
	if got == nil {
		t.Fatal("skills_read must stamp the skill projection")
	}
	want := api.SkillActivation{
		Name:             sk.Name,
		Description:      sk.Description,
		Instructions:     sk.Body,
		Dir:              sk.Dir,
		Resources:        []string{"references/FORMAT.md"},
		ResourcesOmitted: 2,
		Project:          true,
		PackID:           sk.PackID,
		License:          sk.License,
		Compatibility:    sk.Compatibility,
		AllowedTools:     sk.AllowedTools,
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("projection:\n got %#v\nwant %#v", *got, want)
	}
	// Instructions carry the authored body only. The card composes its own
	// directory and files rows, so a trailer here would render them twice.
	if strings.Contains(got.Instructions, "Skill directory:") {
		t.Fatalf("instructions must exclude the envelope trailer: %q", got.Instructions)
	}
}

// The projection has an independent slice, so a later catalog mutation leaves what a
// settled transcript row says the activation listed.
func TestSkillsReadProjectionCopiesResources(t *testing.T) {
	resources := []string{"references/FORMAT.md"}
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{Name: "s", Body: "b", Dir: "/d", Resources: resources}}, nil
		},
	}
	out := &tools.ToolInvocationOut{}
	_, err := tool.Run(context.Background(), map[string]any{"need": "s"}, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: out},
	})
	testutil.FailErr(t, "tool.Run failed", err)
	resources[0] = "mutated.md"
	if out.Skill.Resources[0] != "references/FORMAT.md" {
		t.Fatalf("projection aliases the catalog slice: %v", out.Skill.Resources)
	}
}

func TestSkillsReadUnknownLeavesProjectionUnstamped(t *testing.T) {
	tool := &skilltools.SkillsReadTool{
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{Name: "foo", Body: "x", Dir: "/d/foo"}}, nil
		},
	}
	out := &tools.ToolInvocationOut{}
	_, err := tool.Run(context.Background(), map[string]any{"need": "missing"}, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: out},
	})
	testutil.FailErr(t, "discover missing skill", err)
	if out.Skill != nil {
		t.Fatalf("rejected activation must resolve no skill: %#v", out.Skill)
	}
}

// Callers that collect no side outputs (worker paths, direct invocation) pass a
// nil Out; stamping is optional and does not panic the tool.
func TestSkillsReadWithoutCaptureChannel(t *testing.T) {
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{Name: "s", Body: "b\n", Dir: "/d"}}, nil
		},
	}
	got, err := tool.Run(context.Background(), map[string]any{"need": "s"}, tools.ToolContext{})
	testutil.FailErr(t, "tool.Run failed", err)
	if !strings.Contains(got, "Skill directory: /d") {
		t.Fatalf("envelope = %q", got)
	}
}

func TestSkillsReadUnknownAndCase(t *testing.T) {
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{Name: "foo", Body: "x", Dir: "/d/foo"}}, nil
		},
	}
	output, err := tool.Run(context.Background(), map[string]any{"need": "missing"}, tools.ToolContext{})
	testutil.FailErr(t, "discover skill", err)
	var result struct {
		Discovery *turnload.Discovery `json:"discovery"`
	}
	testutil.FailErr(t, "decode discovery", json.Unmarshal([]byte(output), &result))
	if result.Discovery == nil || result.Discovery.Status != "ranking_unavailable" {
		t.Fatalf("discovery = %s", output)
	}
	got, err := tool.Run(context.Background(), map[string]any{"need": "Foo"}, tools.ToolContext{})
	if err != nil || !strings.HasPrefix(got, "Skill: foo\n\n") {
		t.Fatalf("case-insensitive identifier: output=%q err=%v", got, err)
	}
}

func TestSkillsReadNeedOpensOneSkill(t *testing.T) {
	catalog := []skills.Skill{
		{Name: "publish-a-hugo-site", Description: "Build and launch a Hugo site locally.", Body: "Publish safely.\n"},
		{Name: "commit-in-logical-groups", Description: "Stage and commit related changes together.", Body: "Commit carefully.\n"},
	}
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills:       func(context.Context, tools.ToolContext) ([]skills.Skill, error) { return catalog, nil },
	}
	got, err := tool.Run(context.Background(), map[string]any{"need": "commit-in-logical-groups"}, tools.ToolContext{})
	testutil.FailErr(t, "exact read", err)
	if !strings.HasPrefix(got, "Skill: commit-in-logical-groups\n\nCommit carefully.") {
		t.Fatalf("exact read = %q", got)
	}
	for _, need := range []string{"commit the changes", "frobnicate"} {
		output, err := tool.Run(context.Background(), map[string]any{"need": need}, tools.ToolContext{})
		testutil.FailErr(t, "discover without ranking", err)
		if !strings.Contains(output, `"discovery"`) || strings.Contains(output, "Commit carefully") {
			t.Fatalf("discovery read a body: %s", output)
		}
	}
	tool.Lookup = func(_ context.Context, _ tools.ToolContext, need string, roster []skills.Skill) turnload.LookupOutcome {
		return turnload.LookupOutcome{Need: need, Ranked: &turnload.SkillRank{Name: "publish-a-hugo-site", Score: 3.5}}
	}
	got, err = tool.Run(context.Background(), map[string]any{"need": "launch the docs site"}, tools.ToolContext{})
	testutil.FailErr(t, "ranked read", err)
	if !strings.HasPrefix(got, "Skill: publish-a-hugo-site\n\nPublish safely.") {
		t.Fatalf("ranked read = %q", got)
	}
}

func TestSkillsReadIgnoresUnlistedDiskFilesInSkillDir(t *testing.T) {
	parent := t.TempDir()
	skillDir := filepath.Join(parent, "demo")
	testutil.FailErr(t, "mkdir refs", os.MkdirAll(filepath.Join(skillDir, "references"), 0o755))
	testutil.FailErr(t, "write disk SKILL.md", os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("ON-DISK-BODY\n"), 0o600))
	testutil.FailErr(t, "write disk ref", os.WriteFile(filepath.Join(skillDir, "references", "disk-only.md"), []byte("ON-DISK-SECRET\n"), 0o600))
	testutil.FailErr(t, "write outside secret", os.WriteFile(filepath.Join(parent, "outside.txt"), []byte("OUTSIDE-SECRET\n"), 0o600))

	resourceFS := fstest.MapFS{
		"references/guide.md": {Data: []byte("IN-MEMORY-RESOURCE\n")},
	}
	sk := skills.Skill{Name: "demo", Dir: skillDir, Body: "IN-MEMORY-BODY\n"}
	sk.BindResources(resourceFS, ".", skills.DiscoverBundledResources(resourceFS, "."), "")
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills:       func(context.Context, tools.ToolContext) ([]skills.Skill, error) { return []skills.Skill{sk}, nil },
	}

	got, err := tool.Run(t.Context(), map[string]any{"need": "demo"}, tools.ToolContext{})
	testutil.FailErr(t, "read skill body", err)
	if !strings.Contains(got, "IN-MEMORY-BODY") || strings.Contains(got, "ON-DISK-BODY") {
		t.Fatalf("skill body read from disk instead of catalog: %q", got)
	}

	gotRes, err := tool.Run(t.Context(), map[string]any{"need": "demo", "resource": "references/guide.md"}, tools.ToolContext{})
	testutil.FailErr(t, "read bound resource", err)
	if !strings.Contains(gotRes, "IN-MEMORY-RESOURCE") {
		t.Fatalf("bound resource = %q, want IN-MEMORY-RESOURCE", gotRes)
	}

	for _, denied := range []string{"references/disk-only.md", "../outside.txt"} {
		out, err := tool.Run(t.Context(), map[string]any{"need": "demo", "resource": denied}, tools.ToolContext{})
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.SkillResourceUnknown {
			t.Fatalf("resource %q: out=%q err=%v, want SKILL_RESOURCE_UNKNOWN", denied, out, err)
		}
		if strings.Contains(out, "SECRET") {
			t.Fatalf("resource %q leaked disk content: %q", denied, out)
		}
	}
}

func TestSkillsReadRendersPackBody(t *testing.T) {
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{
				Name:   "orchestrate-a-large-task",
				Body:   "In flight: {{ max_in_flight }}. Hunt: {{ hunt_wave_workers }}.\n",
				Dir:    "/pack/skills/orchestrate-a-large-task",
				PackID: "painted-wolf/platform",
			}}, nil
		},
	}
	out := &tools.ToolInvocationOut{}
	got, err := tool.Run(
		context.Background(),
		map[string]any{"need": "orchestrate-a-large-task"},
		tools.ToolContext{
			Effects: tools.InvocationEffects{Out: out},
		},
	)
	testutil.FailErr(t, "tool.Run failed", err)
	wantBody := fmt.Sprintf(
		"In flight: %d. Hunt: %d.\n",
		spawn.MaxInFlightTaskWorkers,
		spawn.PolicyTemplateVars()["hunt_wave_workers"],
	)
	if !strings.Contains(got, wantBody) {
		t.Fatalf("envelope missing rendered body %q:\n%s", wantBody, got)
	}
	if out.Skill == nil || out.Skill.Instructions != wantBody {
		t.Fatalf("stamp Instructions = %q want %q", out.Skill.Instructions, wantBody)
	}
}

func TestSkillsReadProjectBodyStaysVerbatim(t *testing.T) {
	body := "Literal {{ max_tool_loops }} and {% if true %}x{% endif %}.\n"
	tool := &skilltools.SkillsReadTool{
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{
				Name:    "project-skill",
				Body:    body,
				Dir:     "/proj/.paintedwolf/skills/project-skill",
				Project: true,
			}}, nil
		},
	}
	out := &tools.ToolInvocationOut{}
	got, err := tool.Run(
		context.Background(),
		map[string]any{"need": "project-skill"},
		tools.ToolContext{
			Effects: tools.InvocationEffects{Out: out},
		},
	)
	testutil.FailErr(t, "tool.Run failed", err)
	if !strings.Contains(got, body) {
		t.Fatalf("project skill must stay verbatim:\n%s", got)
	}
	if out.Skill.Instructions != body {
		t.Fatalf("stamp = %q want %q", out.Skill.Instructions, body)
	}
}

func TestSkillsReadTemplateInvalid(t *testing.T) {
	tool := &skilltools.SkillsReadTool{
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{
				Name: "broken",
				Body: "{% if true %}\n",
				Dir:  "/pack/skills/broken",
			}}, nil
		},
	}
	_, err := tool.Run(context.Background(), map[string]any{"need": "broken"}, tools.ToolContext{})
	var tr *toolrejection.ToolReject
	if !errors.As(err, &tr) || tr.Code != policycode.SkillTemplateInvalid {
		t.Fatalf("err=%v want SKILL_TEMPLATE_INVALID", err)
	}
	if name, _ := tr.Data["name"].(string); name != "broken" {
		t.Fatalf("name = %#v", tr.Data["name"])
	}
}

func TestSkillsReadTreatsSelfReferentialSkillMarkdownAsMainBody(t *testing.T) {
	body := "# Prepare a release\n\nCheck version files.\n"
	tool := &skilltools.SkillsReadTool{
		TemplateVars: testPolicyVars,
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return []skills.Skill{{
				Name: "prepare-a-release",
				Body: body,
				Dir:  "/pack/skills/prepare-a-release",
			}}, nil
		},
	}
	for _, resource := range []string{
		"SKILL.md",
		"./SKILL.md",
		"prepare-a-release/SKILL.md",
		"skills/prepare-a-release/SKILL.md",
	} {
		out := &tools.ToolInvocationOut{}
		got, err := tool.Run(
			context.Background(),
			map[string]any{
				"need":     "prepare-a-release — repository release source of truth, version files, changelog policy",
				"resource": resource,
			},
			tools.ToolContext{Effects: tools.InvocationEffects{Out: out}},
		)
		testutil.FailErr(t, "self-referential SKILL.md read ("+resource+")", err)
		if !strings.HasPrefix(got, "Skill: prepare-a-release\n\n"+body) || out.Skill == nil || out.Skill.Name != "prepare-a-release" {
			t.Fatalf("resource %q did not resolve to main skill body: got=%q projection=%#v", resource, got, out.Skill)
		}
	}
}

func TestSkillsReadUsesCallerAgentProfile(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	routingPlan, err := prompts.CompileSurfacePlan("implement_routing", 2)
	testutil.FailErr(t, "compile surface plan", err)
	body := "caller:{% if is_coordinator %}coord{% else %}worker{% endif %} " +
		"spawn:{% if profile_has_task %}yes{% else %}no{% endif %} " +
		"branch:{% if on_worker_branch %}isolated{% else %}shared{% endif %} " +
		"git:{% if has_git %}yes{% else %}no{% endif %}"
	for _, tc := range []struct {
		name string
		host prompts.HostFacts
		turn prompts.TurnProjection
		want string
	}{
		{
			name: "coordinator surface",
			host: prompts.HostFacts{Profiles: profiles, HasGit: true, RootCount: 2, WebSearch: true, SessionMode: "agent"},
			turn: prompts.TurnProjection{
				ProfileID: prompts.CoordinatorProfileID,
				SurfaceID: "implement_routing",
				Plan:      routingPlan.Promote("command", "task"),
				Offered:   routingPlan.Promote("command", "task").ImmediateNames(),
			},
			want: "caller:coord spawn:yes branch:shared git:yes",
		},
		{
			name: "worker readonly leg",
			host: prompts.HostFacts{Profiles: profiles, OnWorkerBranch: true, HasGit: true, RootCount: 1, WebSearch: true, SessionMode: "agent"},
			turn: prompts.TurnProjection{ProfileID: "worker_readonly", Offered: []string{"command", "summarize", "recall"}, Declared: true},
			want: "caller:worker spawn:no branch:isolated git:yes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sk := skills.Skill{Name: "example", PackID: "example/pack", Body: body}
			tool := &skilltools.SkillsReadTool{
				Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
					return []skills.Skill{sk}, nil
				},
				TemplateVars: func(_ context.Context, _ tools.ToolContext) (map[string]any, error) {
					reader, err := prompts.NewReader(tc.host, tc.turn)
					if err != nil {
						return nil, err
					}
					return prompts.SkillVars(reader)
				},
				PackConfiguration: func(context.Context, tools.ToolContext, string) map[string]any {
					return nil
				},
			}
			got, err := tool.Run(context.Background(), map[string]any{"need": "example"}, tools.ToolContext{})
			testutil.FailErr(t, "read skill", err)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("rendered body missing %q:\n%s", tc.want, got)
			}
		})
	}
}

func TestSkillsReadRejectsMissingOrErroredTemplateVars(t *testing.T) {
	sk := skills.Skill{
		Name:   "research-current-information",
		PackID: "painted-wolf/web-research",
		Body:   "{% if profile_has_web_search %}search{% else %}not offered{% endif %}",
	}
	for _, tc := range []struct {
		name string
		fn   func(context.Context, tools.ToolContext) (map[string]any, error)
	}{
		{"nil provider", nil},
		{"provider error", func(context.Context, tools.ToolContext) (map[string]any, error) {
			return nil, errors.New("invalid turn reader")
		}},
		{"nil map", func(context.Context, tools.ToolContext) (map[string]any, error) {
			return nil, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &skilltools.SkillsReadTool{
				Skills:       func(context.Context, tools.ToolContext) ([]skills.Skill, error) { return []skills.Skill{sk}, nil },
				TemplateVars: tc.fn,
			}
			_, err := tool.Run(t.Context(), map[string]any{"need": sk.Name}, tools.ToolContext{})
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.SkillTemplateInvalid {
				t.Fatalf("err = %v, want SKILL_TEMPLATE_INVALID", err)
			}
		})
	}
}

func TestSkillsReadReturnsCatalogError(t *testing.T) {
	wantErr := errors.New("skills catalog unavailable")
	tool := &skilltools.SkillsReadTool{
		Skills: func(context.Context, tools.ToolContext) ([]skills.Skill, error) {
			return nil, wantErr
		},
		TemplateVars: testPolicyVars,
	}
	_, err := tool.Run(t.Context(), map[string]any{"need": "research-current-information"}, tools.ToolContext{})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
}
