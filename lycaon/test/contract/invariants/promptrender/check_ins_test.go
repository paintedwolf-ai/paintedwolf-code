//go:build !race

package promptrender

import (
	"maps"
	"regexp"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// addedCheckIn is a coordination tool that exists only in the test catalog.
const addedCheckIn = "added_check_in"

var backticked = regexp.MustCompile("`([^`]+)`")

// namedCheckIns is the set of catalog check-in tools text names.
func namedCheckIns(text string, chatItems map[string]string) []string {
	var out []string
	for _, m := range backticked.FindAllStringSubmatch(text, -1) {
		if chatItems[m[1]] != "" && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return out
}

// catalogCheckIns is the set of tools that chatItems declares.
func catalogCheckIns(tools []string, chatItems map[string]string) []string {
	var out []string
	for _, tool := range tools {
		if chatItems[tool] != "" && !slices.Contains(out, tool) {
			out = append(out, tool)
		}
	}
	slices.Sort(out)
	return out
}

func profileTools(p sandbox.ToolProfile) []string {
	var out []string
	for name, on := range p.Tools {
		if on {
			out = append(out, name)
		}
	}
	return out
}

// rosterRows maps each agent id to the rows that name it and the lines under them.
func rosterRows(text string, agents map[string]bool) map[string]string {
	rows := map[string]string{}
	for _, b := range toolvocabtest.SplitRosterClaims(text, agents).Rows {
		rows[b.AgentID] += b.Row + "\n" + b.Under + "\n"
	}
	return rows
}

// Every bundled agent's roster row names exactly the catalog check-in tools
// its profile holds, and a catalog-only addition reaches every row.
func TestRosterCheckInsFollowCatalog(t *testing.T) {
	s, err := LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock", err)
	defer holdRecipients()()
	reps, err := cachedCoordinatorReps()
	contractcheck.FailErr(t, "coordinator reps", err)
	idx := slices.IndexFunc(reps, func(cr coordRep) bool { return cr.state.RootCount > 0 })
	if idx < 0 {
		t.Fatal("no stock coordinator with a folder")
	}
	reader := reps[idx].auth.Reader
	agents, err := agentdef.LoadEffectiveWithCatalog(s.Catalog)
	contractcheck.FailErr(t, "load agents", err)
	var ids []string
	for _, a := range agents {
		ids = append(ids, a.ID)
	}
	data, err := prompts.LoadSpawnRosterSurface(ids, spawn.MaxInFlightTaskWorkers, nil, s.Catalog, s.Profiles)
	contractcheck.FailErr(t, "LoadSpawnRosterSurface", err)
	inj := prompts.NewInjectRenderer(s.Engine())
	render := func(data prompts.SpawnRosterData) map[string]string {
		vars := prompts.SpawnRosterTemplateVars(data, nil)
		vars["repo_known_empty"] = false
		vars["allowed_agents"] = ids
		text, err := anchor.RenderInformWithReader(t.Context(), anchor.InjectImplementSpawn,
			anchor.MatchContext{Surface: "coordinator", SessionID: "sess-check-ins"}, inj, reader, vars)
		contractcheck.FailErr(t, "render implement-spawn", err)
		return rosterRows(text, stockAgentIDs(s))
	}

	for _, catalog := range []map[string]string{toolpresentation.ChatItems(), withAddedCheckIn()} {
		roster := data
		roster.SpawnAgents = slices.Clone(data.SpawnAgents)
		for i, a := range roster.SpawnAgents {
			roster.SpawnAgents[i].CheckIns = prompts.CheckInsFrom(append(slices.Clone(a.EnabledTools), addedCheckIn), catalog)
		}
		rows := render(roster)
		reached := map[string]bool{}
		for _, a := range roster.SpawnAgents {
			row, ok := rows[a.ID]
			if !ok {
				t.Fatalf("agent %q has no roster row", a.ID)
			}
			want := catalogCheckIns(append(slices.Clone(a.EnabledTools), addedCheckIn), catalog)
			if got := namedCheckIns(row, catalog); !slices.Equal(got, want) {
				t.Errorf("agent %q row names check-ins %v, catalog and profile give %v:\n%s", a.ID, got, want, row)
			}
			for _, tool := range want {
				reached[catalog[tool]] = true
			}
		}
		for _, item := range toolpresentation.ChatItemValues() {
			if !reached[item] {
				t.Errorf("roster reached chat items %v; %q must be rendered", reached, item)
			}
		}
	}

	// The bundled roster's own views carry the profile's catalog check-ins.
	for _, a := range data.SpawnAgents {
		var got []string
		for _, c := range a.CheckIns {
			got = append(got, c.Tool)
		}
		if want := catalogCheckIns(a.EnabledTools, toolpresentation.ChatItems()); !slices.Equal(got, want) {
			t.Errorf("agent %q check-ins %v, want %v", a.ID, got, want)
		}
	}
}

// Every stock worker's assignment names exactly the catalog check-in tools
// its profile holds; coordinators hold none.
func TestAssignmentCheckInsFollowCatalog(t *testing.T) {
	s, err := LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock", err)
	defer holdRecipients()()
	coords, err := cachedCoordinatorReps()
	contractcheck.FailErr(t, "coordinator reps", err)
	for _, cr := range coords {
		if v, ok := cr.auth.Reader.Facts()["worker_check_ins"].([]map[string]any); ok && len(v) > 0 {
			t.Errorf("coordinator %s has worker_check_ins %v", cr.state.ID, v)
		}
	}
	workers, err := cachedWorkerReps()
	contractcheck.FailErr(t, "worker reps", err)
	profiles := map[string]sandbox.ToolProfile{}
	for _, p := range s.Profiles {
		profiles[p.ID] = p
	}
	inj := prompts.NewInjectRenderer(s.Engine())
	engine := s.Engine()
	catalog := toolpresentation.ChatItems()
	added := withAddedCheckIn()
	reached := map[string]bool{}
	rendered := 0
	for _, wr := range workers {
		if wr.ws.Overlay.ID != "stock" {
			continue
		}
		prof, ok := profiles[wr.auth.Reader.ProfileID()]
		if !ok {
			continue
		}
		in := inject.WorkerTaskAssignmentInput{
			Reader: wr.auth.Reader, SessionID: "wsess-check-ins", ProjectDir: ".", AgentType: wr.ws.AgentID,
			WorkerName: "w-alpha", WorkerJobID: "job-1",
			Scope: api.TaskScope{Mode: api.TaskScopeModeRead},
		}
		text, err := inject.RenderWorkerTaskAssignment(t.Context(), inj, in)
		contractcheck.FailErr(t, "render worker-task-assignment "+wr.ws.ID, err)
		rendered++
		want := catalogCheckIns(profileTools(prof), catalog)
		if got := namedCheckIns(text, catalog); !slices.Equal(got, want) {
			t.Errorf("worker %s (profile %s) assignment names check-ins %v, catalog and profile give %v", wr.ws.ID, prof.ID, got, want)
		}
		for _, tool := range want {
			reached[catalog[tool]] = true
		}

		// A catalog-only addition reaches the assignment through the same fact.
		vars := wr.auth.Reader.Facts()
		maps.Copy(vars, map[string]any{"agent_type": wr.ws.AgentID, "goal": "Complete the assigned slice.", "done_when": []string{"Verified"}})
		base, err := engine.Render(t.Context(), "inject/worker-task-assignment.md", vars)
		contractcheck.FailErr(t, "render base assignment", err)
		plan := append(append(wr.auth.Reader.Offered(), wr.auth.Reader.Requestable()...), addedCheckIn)
		vars["worker_check_ins"] = prompts.CheckInVars(prompts.CheckInsFrom(plan, added))
		withAdded, err := engine.Render(t.Context(), "inject/worker-task-assignment.md", vars)
		contractcheck.FailErr(t, "render assignment with added check-in", err)
		if got, want := namedCheckIns(withAdded, added), catalogCheckIns(plan, added); !slices.Equal(got, want) || base == withAdded {
			t.Errorf("worker %s: catalog addition renders check-ins %v, want %v (changed=%t)", wr.ws.ID, got, want, base != withAdded)
		}
	}
	if rendered == 0 {
		t.Fatal("no stock worker assignment rendered")
	}
	for _, item := range toolpresentation.ChatItemValues() {
		if !reached[item] {
			t.Errorf("assignments reached chat items %v; %q must be rendered", reached, item)
		}
	}
}

func withAddedCheckIn() map[string]string {
	out := toolpresentation.ChatItems()
	out[addedCheckIn] = toolpresentation.ChatItemValues()[0]
	return out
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
