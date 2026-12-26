package contract

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hintregistry"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolschema"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func commandEnabledToolProfiles(t *testing.T) []sandbox.ToolProfile {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	out := make([]sandbox.ToolProfile, 0, len(profiles))
	for _, p := range profiles {
		if p.Tools["command"] {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		t.Fatal("expected at least one tool profile with command enabled")
	}
	return out
}

func TestCommandEnabledToolProfilesRenderCommandSurface(t *testing.T) {
	t.Parallel()
	configRoot := filepath.Join(contractcheck.RepoRoot(t), "lycaon")
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(configRoot, "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	contractcheck.FailErr(t, "LoadSchemaDir", err)
	entries, err := hintregistry.ListEffective()
	contractcheck.FailErr(t, "list hint registry", err)
	hints, err := prompts.LoadHintCodeRowsFromEntries(entries)
	contractcheck.FailErr(t, "LoadHintCodeRowsFromEntries", err)

	for _, profile := range commandEnabledToolProfiles(t) {
		t.Run(profile.ID, func(t *testing.T) {
			t.Parallel()
			data, err := prompts.LoadAgentToolSurface(profile.ID, nil, hints, nil, schemas, []sandbox.ToolProfile{profile})
			contractcheck.FailErr(t, "LoadAgentToolSurface", err)
			reader, err := prompts.NewReader(prompts.HostFacts{
				Profiles:          []sandbox.ToolProfile{profile},
				Schemas:           schemas,
				RootCount:         1,
				WebSearch:         true,
				SessionScratchDir: filepath.Join(t.TempDir(), "session-scratch"),
			}, prompts.TurnProjection{
				ProfileID: profile.ID,
				Declared:  true,
			})
			contractcheck.FailErr(t, "NewReader", err)
			vars, err := prompts.Vars(reader, nil)
			contractcheck.FailErr(t, "prompts.Vars", err)
			out, err := engine.Render(context.Background(), prompts.AgentToolSurfacePartialRef, vars)
			contractcheck.FailErr(t, "Render agent-tool-surface", err)
			if strings.TrimSpace(out) == "" {
				t.Fatalf("profile %q rendered an empty tool surface", profile.ID)
			}
			if data.CommandEffects != profile.CommandEffects || data.CommandDeferred != profile.ToolDeferred("command") {
				t.Fatalf("command surface lost profile facts: %+v", data)
			}
			if !data.CommandDeferred {
				found := false
				for _, tool := range data.Tools {
					if tool.Name == "command" {
						found = slices.Contains(tool.RequiredArgs, "command")
					}
				}
				if !found {
					t.Fatal("command schema's required source argument is unreachable")
				}
			}
		})
	}
}

// A profile without command, as a pack may declare one, renders its tools
// without command facts.
func TestCommandFreeToolProfilesExcludeCommandSurface(t *testing.T) {
	t.Parallel()
	configRoot := filepath.Join(contractcheck.RepoRoot(t), "lycaon")
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(configRoot, "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	contractcheck.FailErr(t, "LoadSchemaDir", err)

	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	for _, profile := range profiles {
		profile.Tools = maps.Clone(profile.Tools)
		delete(profile.Tools, "command")
		t.Run(profile.ID, func(t *testing.T) {
			t.Parallel()
			reader, err := prompts.NewReader(prompts.HostFacts{
				Profiles:  []sandbox.ToolProfile{profile},
				Schemas:   schemas,
				RootCount: 1,
				WebSearch: true,
			}, prompts.TurnProjection{
				ProfileID: profile.ID,
				Declared:  true,
			})
			contractcheck.FailErr(t, "NewReader", err)
			vars := reader.Facts()
			offered, ok := vars["profile_has_command"].(bool)
			if !ok {
				t.Fatalf("profile_has_command = %#v, want a bool fact", vars["profile_has_command"])
			}
			if offered {
				t.Fatalf("profile %q offers command without granting it", profile.ID)
			}
			_, err = engine.Render(context.Background(), prompts.AgentToolSurfacePartialRef, vars)
			contractcheck.FailErr(t, "Render agent-tool-surface", err)
		})
	}
}
