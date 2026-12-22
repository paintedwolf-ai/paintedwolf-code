package prompts_test

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestDatabaseTeachingArmsAndTokenBudget(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "0")
	for _, candidate := range prompts.DatabaseTrials() {
		t.Setenv(prompts.DatabaseTrialEnv, string(candidate))
		if arm := prompts.DatabaseDiscoveryFor("unqualified", "any"); arm != prompts.DatabaseIndex {
			t.Fatal("unqualified route ignored the default", arm)
		}
	}
	if !configdir.IsDevelopmentBuild() {
		return
	}
	t.Setenv(configdir.EnvHarness, "1")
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
			render := func(arm prompts.DatabaseDiscovery) (string, string) {
				t.Setenv(prompts.DatabaseTrialEnv, string(arm))
				discovery := prompts.DatabaseDiscoveryFor("fixture", "trial")
				if discovery != arm {
					t.Fatal(discovery)
				}
				rows, _ := prompts.WorkspaceRootRows(refs, "src")
				rows[0]["database_root_generation"] = int64(24)
				rows[0]["database_candidate"] = prompts.DatabaseCandidate{FolderBinding: prompts.BindFolder(refs[0], profile.ID), RootGeneration: 24, Python: true, Basename: label + ".db", Namespace: "db_2", Operand: "\"$db_2/" + label + ".db\"", Writable: true, Discovery: discovery}
				vars, err := prompts.Vars(reader, map[string]any{"workspace_roots": rows})
				testutil.FailErr(t, "vars", err)
				row := vars["workspace_roots"].([]map[string]any)[0]
				if row["id"] != nil || rows[0]["id"] != refs[0].ID {
					t.Fatal("template variables leaked or mutated the cached root identity")
				}
				_, visible := row["database"]
				claim, _ := row["database"].(prompts.DatabaseClaim)
				teaching := claim.Namespace != ""
				py := claim.PythonOperand.Basename != ""
				if visible != (arm != prompts.DatabaseAbsent && arm != prompts.DatabaseUndisclosed) || teaching != (arm == prompts.DatabaseWorked) || py != (teaching && len(claim.Operand) <= 24) || claim.PythonHelp != (teaching && !py) {
					t.Fatal("incorrect arm", arm, row)
				}
				text, err := engine.Render(ctx, "partials/workspace-roots.md", vars)
				testutil.FailErr(t, "workspace", err)
				// An optional lesson must never consume the first word of the
				// following block, even when the lesson has no trailing line break.
				address, err := engine.Render(ctx, "partials/multi-root-addressing.md", vars)
				testutil.FailErr(t, "addressing", err)
				block := strings.TrimSpace(address)
				prefix, _, found := strings.Cut(text, block)
				if !found || block == "" || !strings.HasSuffix(prefix, "\n") {
					t.Fatalf("%s: merged addressing block", arm)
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
			undeclared, plainNotice := render(prompts.DatabaseUndisclosed)
			names, namesNotice := render(prompts.DatabaseNames)
			if names == undeclared || namesNotice == plainNotice {
				t.Fatal("names control missing")
			}
			lessons := map[prompts.DatabaseDiscovery]string{}
			seen := map[string]prompts.DatabaseDiscovery{names: prompts.DatabaseNames}
			for _, arm := range prompts.DatabaseTrials() {
				if arm == prompts.DatabaseNames || arm == prompts.DatabaseUndisclosed {
					continue
				}
				text, notice := render(arm)
				if arm == prompts.DatabaseAbsent {
					if text != undeclared || notice != plainNotice {
						t.Fatal("undisclosed leaked into output")
					}
					continue
				}
				if (notice != namesNotice) != (arm == prompts.DatabaseIndex) {
					t.Fatalf("%s wrong discovery on change", arm)
				}
				if prev, ok := seen[text]; ok {
					t.Fatalf("%s collapsed into %s", arm, prev)
				}
				seen[text], lessons[arm] = arm, text
			}
			// The scope intervention may add prose to the ranked example only.
			// Every other byte, including root rows and executable SQL, must survive.
			before, after := lessons[prompts.DatabaseWithExample], lessons[prompts.DatabaseWithScope]
			prefix, suffix := 0, 0
			for prefix < len(before) && prefix < len(after) && before[prefix] == after[prefix] {
				prefix++
			}
			for suffix < len(before)-prefix && suffix < len(after)-prefix && before[len(before)-1-suffix] == after[len(after)-1-suffix] {
				suffix++
			}
			if prefix+suffix != len(before) || len(after) <= len(before) {
				t.Fatal("ranking scope changed existing teaching")
			}
			added := after[prefix : len(after)-suffix]
			if strings.TrimSpace(added) == "" || strings.Contains(added, "`") {
				t.Fatal("ranking scope must add prose only")
			}
			for _, codec := range []string{"cl100k_base", "o200k_base"} {
				counter, err := tokenest.NewCounter(codec)
				testutil.FailErr(t, "tokenizer", err)
				count := func(value string) int {
					n, err := counter.Count(value)
					testutil.FailErr(t, "count tokens", err)
					return n
				}
				for _, arm := range prompts.DatabaseTrials() {
					text, ok := lessons[arm]
					if !ok {
						continue
					}
					lesson := count(text) - count(names)
					t.Logf("mode=%s codec=%s label_bytes=%d arm=%s explanation=%d bytes=%d row=%d notice=%d", mode, codec, len(label), arm, lesson, len(text)-len(names), count(names)-count(undeclared), count(namesNotice)-count(plainNotice))
					if lesson <= 0 || lesson > 192 {
						t.Fatalf("%s explanation has %d tokens", arm, lesson)
					}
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
		candidate := prompts.DatabaseCandidate{FolderBinding: prompts.BindFolder(ref, profile.ID), RootGeneration: 1, Python: true, PythonWritable: true, Namespace: ns, Operand: operand, Basename: v + ".db", Writable: true, Discovery: prompts.DatabaseWorked}
		input := map[string]any{"id": "id", "label": label, "variable": v, "path": ref.Path, "database_root_generation": int64(1), "database_candidate": candidate}
		got := prompts.DatabaseClaims(reader, []map[string]any{input})[0]
		claim := prompts.DatabaseClaim{Operand: operand, Namespace: ns, Writable: true, Save: true, PythonSave: true, Example: true}
		claim.PythonOperand = prompts.PythonDatabase{Namespace: strconv.Quote(ns), Basename: strconv.Quote(v + ".db")}
		want := map[string]any{"id": "id", "label": label, "variable": v, "path": ref.Path, "database": claim}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected facts for %q: %#v", v, got)
		}
		if !reflect.DeepEqual(prompts.WorkspacePythonFacts(ns, candidate.Basename, true), map[string]any{"workspace_operand": claim.PythonOperand, "workspace_writable": true}) {
			t.Fatalf("wrong help operand for %q", v)
		}
	}
}
