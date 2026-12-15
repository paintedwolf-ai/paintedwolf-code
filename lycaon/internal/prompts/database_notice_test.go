package prompts_test

import (
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// A live notice can publish each current root's binding and one default
// discovery call. Exercise the change list and inventory independently.
// Equal labels do not establish identity across replacement or detach.
func TestRootNoticesUseCurrentDatabaseBindings(t *testing.T) {
	plan := toolsurface.Compile([]string{"command", "python"}, nil)
	profile := sandbox.ToolProfile{ID: prompts.CoordinatorProfileID, Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}
	a := projectroot.RootRef{ID: "a", Label: "one", Variable: "one", Path: "/one", IsPrimary: true}
	b := projectroot.RootRef{ID: "b", Label: "two", Variable: "two", Path: "/two"}
	renamed := a
	renamed.Label, renamed.Variable = "new", "new"
	replacement := a
	replacement.ID, replacement.Path = "c", "/new"
	for _, tc := range []struct {
		name          string
		before, after []projectroot.RootRef
		kinds         []string
	}{
		{"addition", []projectroot.RootRef{a}, []projectroot.RootRef{a, b}, []string{"added"}},
		{"rename", []projectroot.RootRef{a, b}, []projectroot.RootRef{renamed, b}, []string{"renamed"}},
		{"replacement", []projectroot.RootRef{a, b}, []projectroot.RootRef{replacement, b}, []string{"added", "removed"}},
		{"removal", []projectroot.RootRef{a, b}, []projectroot.RootRef{a}, []string{"removed"}},
		{"detach", []projectroot.RootRef{a}, nil, []string{"removed"}},
		{"reorder", []projectroot.RootRef{a, b}, []projectroot.RootRef{b, a}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{profile}, RootCount: len(tc.after), SessionMode: "agent"}, prompts.TurnProjection{ProfileID: profile.ID, Plan: plan, Offered: plan.ImmediateNames()})
			testutil.FailErr(t, "notice reader", err)
			for _, arm := range prompts.DatabaseTrials() {
				for _, stale := range []string{"", "generation", "identity"} {
					input := prompts.RootsChangedKickData(projectroot.DiffRoots(tc.before, tc.after), tc.after, "")
					expected := map[string]prompts.DatabaseClaim{}
					for i, row := range input["after"].([]map[string]any) {
						ref := tc.after[i]
						c := prompts.DatabaseCandidate{RootID: ref.ID, RootGeneration: 42, Variable: ref.Variable, Label: ref.Label, Operand: "\"$db/" + ref.Label + ".db\"", Namespace: "db", Profile: profile.ID, Writable: ref.ID != "b", Python: true, Basename: ref.Label + ".db", Discovery: arm}
						if stale != "" && i == 0 {
							if stale == "generation" {
								c.RootGeneration--
							} else {
								c.RootID = "old"
								if tc.name == "replacement" {
									c.RootID = a.ID
								}
							}
						} else if arm != prompts.DatabaseAbsent && arm != prompts.DatabaseUndisclosed {
							expected[ref.Label] = prompts.DatabaseClaim{Operand: c.Operand, Writable: c.Writable, Index: arm == prompts.DatabaseIndex && len(expected) == 0}
						}
						row["database_root_generation"] = int64(42)
						row["database_candidate"] = c
						row["database"] = prompts.DatabaseClaim{Operand: "stale"}
					}
					for _, item := range input["changes"].([]map[string]any) {
						item["database"] = prompts.DatabaseClaim{Operand: "stale"}
					}
					out, err := prompts.Vars(reader, input)
					testutil.FailErr(t, "project change", err)
					checkNoticeBindings(t, input, out, tc.kinds, expected, arm, stale)
				}
			}
		})
	}
}

func checkNoticeBindings(t *testing.T, input, out map[string]any, kinds []string, expected map[string]prompts.DatabaseClaim, arm prompts.DatabaseDiscovery, stale string) {
	t.Helper()
	for _, key := range []string{"changes", "after"} {
		rows := out[key].([]map[string]any)
		if len(rows) != len(input[key].([]map[string]any)) || key == "changes" && len(rows) != len(kinds) {
			t.Fatalf("%s row count %d", key, len(rows))
		}
		for i, row := range rows {
			want, visible := expected[row["label"].(string)]
			if key == "changes" {
				if row["kind"] != kinds[i] {
					t.Fatalf("wrong change %v", row)
				}
				if kinds[i] == "removed" {
					want, visible = prompts.DatabaseClaim{}, false
				}
			}
			got, ok := row["database"].(prompts.DatabaseClaim)
			if ok != visible || got != want || row["database_candidate"] != nil || row["database_root_generation"] != nil || row["id"] != nil {
				t.Fatalf("arm=%s stale=%s %s row=%v wanted %+v visible=%t", arm, stale, key, row, want, visible)
			}
		}
	}
}

// An old row can carry a valid-looking key after replacement. Match it against
// the recipient and current root, then continue to the first eligible sibling.
func TestDatabaseFolderProjectionScope(t *testing.T) {
	refs := []projectroot.RootRef{
		{ID: "a", Label: "My App", Variable: "my_app", Path: "/one", IsPrimary: true},
		{ID: "b", Label: "My-App", Variable: "my_app_2", Path: "/two"},
	}
	tools := []string{"python", "command"}
	plan := toolsurface.Compile(tools, nil)
	profile := sandbox.ToolProfile{ID: prompts.CoordinatorProfileID, Tools: map[string]bool{"python": true, "command": true}, CommandEffects: toolcontract.AllCommandEffects()}
	for _, audience := range []string{"both", "no-runtime", "no-python-field", "no-command-field", "no-python", "no-command"} {
		offered := tools
		if audience == "no-command" {
			offered = tools[:1]
		}
		if audience == "no-python" {
			offered = tools[1:]
		}
		schemas := map[string]map[string]any{}
		for tool, field := range map[string]string{"python": "code", "command": "command"} {
			if audience != "no-"+tool+"-field" {
				schemas[tool] = map[string]any{"type": "object", "properties": map[string]any{field: map[string]any{"type": "string"}}}
			}
		}
		reader, err := prompts.NewReader(prompts.HostFacts{RootCount: 2, Profiles: []sandbox.ToolProfile{profile}, PythonServices: toolcontract.PythonServices{Runtime: audience != "no-runtime"}}, prompts.TurnProjection{ProfileID: profile.ID, Plan: plan, Offered: offered, ProjectedSchemas: schemas})
		testutil.FailErr(t, "recipient", err)
		for _, kick := range []bool{false, true} {
			for _, mutation := range []string{"", "profile", "id", "label", "variable", "location", "restricted", "all"} {
				rows, _ := prompts.WorkspaceRootRows(refs, "a")
				data := prompts.RootsChangedKickData(projectroot.DiffRoots(nil, refs), refs, "a")
				key := "after"
				if kick {
					rows = data[key].([]map[string]any)
				} else {
					key = "workspace_roots"
					data = map[string]any{key: rows}
				}
				for i, r := range refs {
					owner := profile.ID
					if mutation == "all" || mutation == "profile" && i == 0 {
						owner = "former"
					}
					prompts.BindPythonFolder(rows[i], r, owner, kick)
					rows[i]["python_folder"] = "stale"
					rows[i]["database_candidate"] = prompts.DatabaseCandidate{RootID: r.ID, RootGeneration: 42, Profile: profile.ID, Discovery: prompts.DatabaseIndex, Variable: r.Variable, Label: r.Label, Operand: "\"$db/" + r.Label + ".db\"", Namespace: "db", Basename: r.Label + ".db"}
					rows[i]["database_root_generation"] = int64(42)
				}
				switch mutation {
				case "location":
					if kick {
						rows[0]["database_location"] = "prior"
					} else {
						rows[0]["path"] = "/reused"
					}
				case "restricted":
					rows[0]["requires_exact_approval"] = true
				case "id", "label", "variable":
					rows[0][mutation] = "new"
				case "", "profile", "all":
				}
				out, err := prompts.Vars(reader, data)
				testutil.FailErr(t, "project workspace", err)
				want := -1
				if mutation != "all" && audience != "no-runtime" && audience != "no-python" && audience != "no-python-field" {
					want = 0
					if mutation != "" {
						want = 1
					}
				}
				for i, row := range out[key].([]map[string]any) {
					folder, shown := row["python_folder"].(string)
					if shown != (i == want) || shown && folder != strconv.Quote(refs[i].Variable) || row["python_folder_candidate"] != nil {
						t.Fatalf("audience=%s changed=%s kick=%t root=%d key=%q want root %d", audience, mutation, kick, i, folder, want)
					}
					if i == 1 && (row["database"] != nil) != (audience != "no-command" && audience != "no-command-field") {
						t.Fatalf("%s: independent command grant lost", audience)
					}
				}
			}
		}
	}
}
