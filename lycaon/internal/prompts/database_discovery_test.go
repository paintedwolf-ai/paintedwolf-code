package prompts_test

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// The standing row and the change notice carry one discovery command and
// no lesson. Measure what a database binding adds to each surface.
func TestDatabaseRowTokenBudget(t *testing.T) {
	ctx := t.Context()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	plan := toolsurface.Compile([]string{"command", "python"}, nil)
	for _, mode := range []string{"agent", "ask"} {
		effects := toolcontract.AllCommandEffects()
		if mode == "ask" {
			effects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
		}
		profile := sandbox.ToolProfile{ID: prompts.CoordinatorProfileID, Tools: map[string]bool{"command": true, "python": true}, CommandEffects: effects}
		reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{profile}, RootCount: 1, SessionMode: mode}, prompts.TurnProjection{ProfileID: profile.ID, Plan: plan, Offered: plan.ImmediateNames()})
		testutil.FailErr(t, "reader", err)
		for _, label := range []string{"src", "long-folder-with-spaces-and-99", strings.Repeat("%25", 4) + "!?", strings.Repeat("%25", 11), strings.Repeat("%25", 71) + "~0123456789abcdef01234567"} {
			refs := []projectroot.RootRef{{ID: "src", Label: label, Variable: "src", Path: "/src", IsPrimary: true}}
			operand := "\"$db_2/" + label + ".db\""
			render := func(bound bool) (string, string) {
				rows, _ := prompts.WorkspaceRootRows(refs, "src")
				candidate := prompts.DatabaseCandidate{FolderBinding: prompts.BindFolder(refs[0], profile.ID), RootGeneration: 24, Operand: operand, Writable: true}
				if bound {
					rows[0]["database_root_generation"] = int64(24)
					rows[0]["database_candidate"] = candidate
				}
				vars, err := prompts.Vars(reader, map[string]any{"workspace_roots": rows})
				testutil.FailErr(t, "vars", err)
				row := vars["workspace_roots"].([]map[string]any)[0]
				if row["id"] != nil || rows[0]["id"] != refs[0].ID {
					t.Fatal("template variables leaked or mutated the cached root identity")
				}
				claim, visible := row["database"].(prompts.DatabaseClaim)
				if visible != bound || bound && claim != (prompts.DatabaseClaim{Operand: operand, Index: true, Writable: mode == "agent"}) {
					t.Fatal("incorrect database claim", row)
				}
				text, err := engine.Render(ctx, "partials/workspace-roots.md", vars)
				testutil.FailErr(t, "workspace", err)
				// The explanation is shared by all rows; this budget is one row's.
				if bound {
					explained, err := engine.Render(ctx, "partials/database-standing.md", vars)
					testutil.FailErr(t, "explanation", err)
					row, rest, found := strings.Cut(text, strings.TrimSpace(explained))
					if !found {
						t.Fatal("the bound row has no explanation")
					}
					text = row + rest
				}
				// The row must never consume the first word of the following block.
				address, err := engine.Render(ctx, "partials/multi-root-addressing.md", vars)
				testutil.FailErr(t, "addressing", err)
				block := strings.TrimSpace(address)
				prefix, _, found := strings.Cut(text, block)
				if !found || block == "" || !strings.HasSuffix(prefix, "\n") {
					t.Fatal("merged addressing block")
				}
				kick := prompts.RootsChangedKickData(projectroot.DiffRoots(nil, refs), refs, "src")
				noticeVars, err := prompts.Vars(reader, kick)
				testutil.FailErr(t, "notice vars", err)
				for _, name := range []string{"changes", "after"} {
					item := noticeVars[name].([]map[string]any)[0]
					if item["id"] != nil || item["database_location"] != nil || kick[name].([]map[string]any)[0]["id"] != refs[0].ID {
						t.Fatal("notice metadata leaked or mutated", name)
					}
				}
				noticeRow := kick["after"].([]map[string]any)[0]
				noticeRow["database_candidate"] = rows[0]["database_candidate"]
				noticeRow["database_root_generation"] = rows[0]["database_root_generation"]
				notice, err := engine.RenderKick(ctx, reader, "coordinator-roots-changed", kick)
				testutil.FailErr(t, "root notice", err)
				return text, notice
			}
			plain, plainNotice := render(false)
			bound, boundNotice := render(true)
			if strings.Count(bound, operand) != 1 || strings.Count(boundNotice, operand) != 1 || strings.Contains(plain, operand) || strings.Contains(plainNotice, operand) {
				t.Fatal("database binding not delivered exactly once per surface")
			}
			for _, codec := range []string{"cl100k_base", "o200k_base"} {
				counter, err := tokenest.NewCounter(codec)
				testutil.FailErr(t, "tokenizer", err)
				count := func(value string) int {
					n, err := counter.Count(value)
					testutil.FailErr(t, "count tokens", err)
					return n
				}
				row, notice := count(bound)-count(plain), count(boundNotice)-count(plainNotice)
				t.Logf("mode=%s codec=%s label_bytes=%d row=%d bytes=%d notice=%d", mode, codec, len(label), row, len(bound)-len(plain), notice)
				if row <= 0 || row > 192 || notice <= 0 || notice > 192 {
					t.Fatalf("database row has %d tokens and notice %d", row, notice)
				}
			}
		}
	}
}

func TestDatabaseProjectionPrivateMetadata(t *testing.T) {
	plan := toolsurface.Compile([]string{"command"}, nil)
	profile := sandbox.ToolProfile{ID: prompts.CoordinatorProfileID, Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()}
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{profile}, RootCount: 1}, prompts.TurnProjection{ProfileID: profile.ID, Plan: plan, Offered: plan.ImmediateNames()})
	testutil.FailErr(t, "reader", err)
	row := map[string]any{"id": "root", "database_location": "witness", "database": prompts.DatabaseClaim{Operand: "stale"}, "database_candidate": true, "database_root_generation": int64(4)}
	other := map[string]any{"changes": []map[string]any{{"id": "file"}}, "after": "revised", "active_root": row}
	intact, err := prompts.Vars(reader, other)
	testutil.FailErr(t, "unrelated vars", err)
	if intact["after"] != "revised" || intact["changes"].([]map[string]any)[0]["id"] != "file" || intact["active_root"].(map[string]any)["id"] != "root" {
		t.Fatal("non-root event rewritten")
	}
	for _, input := range []any{nil, row, []any{row}, []map[string]any{nil, row}} {
		for _, missing := range []string{"after", "changes", ""} {
			vars := map[string]any{"workspace_roots": input, "active_root": row, "new_primary": row, "after": input, "changes": input}
			delete(vars, missing)
			notice := prompts.RootsChangedKickData(projectroot.RootChange{}, nil, "")
			for key, value := range vars {
				notice[key] = value
			}
			delete(notice, missing)
			projected, err := prompts.Vars(reader, notice)
			testutil.FailErr(t, "vars", err)
			for key := range vars {
				switch v := projected[key].(type) {
				case map[string]any:
					if len(v) != 0 {
						t.Fatal(key, v)
					}
				case []map[string]any:
					for _, out := range v {
						if len(out) != 0 {
							t.Fatal(key, out)
						}
					}
				default:
					t.Fatal("unprojected occurrence", key)
				}
			}
			if len(row) != 5 {
				t.Fatal("mutated cached input")
			}
		}
	}
}

// Guard the delivered values rather than the spelling or implementation
// of the producer. Extra keys, stale operands, copy and delegated strings
// all violate the same contract, including those assembled from constants.
func TestDatabaseClaimOrigins(t *testing.T) {
	plan := toolsurface.Compile([]string{"command", "python"}, nil)
	profile := sandbox.ToolProfile{ID: prompts.CoordinatorProfileID, Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{profile}, RootCount: 1, SessionMode: "agent"}, prompts.TurnProjection{ProfileID: profile.ID, Plan: plan, Offered: plan.ImmediateNames()})
	testutil.FailErr(t, "reader", err)
	for i, v := range []string{"x", "src_2", "a\"b", "c\\d", "folder_" + strings.Repeat("z", 32)} {
		label := "root_" + strconv.Itoa(i+1)
		ns := "db_" + strconv.Itoa(i+2)
		operand := `"$` + ns + "/" + label + `.db"`
		ref := projectroot.RootRef{ID: "id", Label: label, Variable: v, Path: "/input"}
		candidate := prompts.DatabaseCandidate{FolderBinding: prompts.BindFolder(ref, profile.ID), RootGeneration: 1, Operand: operand, Writable: true}
		input := map[string]any{"id": "id", "label": label, "variable": v, "path": ref.Path, "database_root_generation": int64(1), "database_candidate": candidate}
		got := prompts.DatabaseClaims(reader, []map[string]any{input})[0]
		want := map[string]any{"id": "id", "label": label, "variable": v, "path": ref.Path, "database": prompts.DatabaseClaim{Operand: operand, Index: true, Writable: true}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected facts for %q: %#v", v, got)
		}
		python := prompts.PythonDatabase{Namespace: strconv.Quote(ns), Basename: strconv.Quote(v + ".db")}
		if !reflect.DeepEqual(prompts.WorkspacePythonFacts(ns, v+".db"), map[string]any{"workspace_operand": python}) {
			t.Fatalf("wrong help operand for %q", v)
		}
	}
}
