//go:build !race

package promptrender

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// rosterRows maps each agent id to the rows that name it and the lines under them.
func rosterRows(text string, agents map[string]bool) map[string]string {
	rows := map[string]string{}
	for _, b := range toolvocabtest.SplitRosterClaims(text, agents).Rows {
		rows[b.AgentID] += b.Row + "\n" + b.Under + "\n"
	}
	return rows
}

// Two workers that run only the built-in programs have the same roster row
// exactly when the host refuses them the same outcomes.
func TestRosterRowsShowWhatBuiltInWorkersCannotDo(t *testing.T) {
	s, err := LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock", err)
	defer holdRecipients()()
	reps, err := cachedCoordinatorReps()
	contractcheck.FailErr(t, "coordinator reps", err)
	idx := slices.IndexFunc(reps, func(cr coordRep) bool { return cr.state.RootCount > 0 })
	if idx < 0 {
		t.Fatal("no stock coordinator with a folder")
	}
	inj := prompts.NewInjectRenderer(s.Engine())
	agents := stockAgentIDs(s)
	id := ""
	for candidate := range agents {
		if id == "" || candidate < id {
			id = candidate
		}
	}
	type outcome struct{ downloads, clones, surfaceVariable bool }
	rows := map[string]outcome{}
	// Whoever can clone can download.
	for _, can := range []outcome{{}, {downloads: true}, {downloads: true, clones: true}} {
		for _, surfaceVariable := range []bool{false, true} {
			view := prompts.SpawnAgentView{ID: id, CanCommand: true, ReadsProject: true, Downloads: can.downloads, Clones: can.clones, SurfaceVariable: surfaceVariable}
			vars := prompts.SpawnRosterTemplateVars(prompts.SpawnRosterData{SpawnAgents: []prompts.SpawnAgentView{view}, MaxInFlight: spawn.MaxInFlightTaskWorkers}, nil)
			vars["repo_known_empty"] = false
			vars["allowed_agents"] = []string{id}
			text, err := anchor.RenderInformWithReader(t.Context(), anchor.InjectImplementSpawn,
				anchor.MatchContext{Surface: "coordinator", SessionID: "sess-limits"}, inj, reps[idx].auth.Reader, vars)
			contractcheck.FailErr(t, "render implement-spawn", err)
			row := rosterRows(text, agents)[id]
			state := outcome{can.downloads, can.clones, surfaceVariable}
			if row == "" {
				t.Fatalf("%+v has no roster row", state)
			}
			if other, taken := rows[row]; taken {
				t.Errorf("%+v and %+v share the row %q", state, other, row)
			}
			rows[row] = state
		}
	}
}
