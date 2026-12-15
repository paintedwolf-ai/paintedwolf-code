package prompts_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// A live notice can publish each current root's binding but never its
// optional lesson. Exercise the change list and inventory independently.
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
							expected[ref.Label] = prompts.DatabaseClaim{Operand: c.Operand, Writable: c.Writable}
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
