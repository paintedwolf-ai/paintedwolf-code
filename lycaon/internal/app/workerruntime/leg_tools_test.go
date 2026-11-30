package workerruntime

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/tools"
)

// A worker leg names exactly what its request offers: skills_read only when
// the compiled catalog holds a skill and watch_control only for an actionable watch.
func TestOfferedLegToolsFollowSkillsAndWatches(t *testing.T) {
	metas := []tools.ToolMeta{{Name: "command"}, {Name: "skills_read"}, {Name: " "}, {Name: "complete_leg"}, {Name: "watch_control"}}
	for _, tc := range []struct {
		name    string
		machine inject.Machine
		watches bool
		want    []string
	}{
		{"empty catalog", inject.Machine{ProfileID: "explore_readonly", SkillCount: 0}, false, []string{"command", "complete_leg"}},
		{"catalog with a skill", inject.Machine{ProfileID: "explore_readonly", SkillCount: 1}, false, []string{"command", "skills_read", "complete_leg"}},
		{"machine not compiled", inject.Machine{}, false, []string{"command", "skills_read", "complete_leg"}},
		{"actionable watch", inject.Machine{ProfileID: "explore_readonly"}, true, []string{"command", "complete_leg", "watch_control"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := offeredLegTools(metas, tc.machine, tc.watches); !slices.Equal(got, tc.want) {
				t.Fatalf("offered leg tools = %v, want %v", got, tc.want)
			}
		})
	}
}
