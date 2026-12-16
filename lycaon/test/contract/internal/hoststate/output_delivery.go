package hoststate

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// OutputSeed describes the request at delivery time. Output is a revocable
// invocation binding, unlike scratch, which also affects projected schemas.
type OutputSeed struct {
	Worker, Scratch bool
	Command, Python bool
	Record, Window  bool
	Catalog         string
	Grant           string
}

// OutputSeeds keeps this delivery-time product separate from the global
// template walk. Each revoked case follows the matching successful grant.
func OutputSeeds() []OutputSeed {
	var rows []OutputSeed
	for mask := 0; mask < 64; mask++ {
		for _, state := range []string{"complete", "building", "terminal-partial"} {
			for _, grant := range []string{"absent", "ready", "revoked"} {
				rows = append(rows, OutputSeed{
					Worker: mask&1 != 0, Scratch: mask&2 != 0, Command: mask&4 != 0, Python: mask&8 != 0,
					Record: mask&16 != 0, Window: mask&32 != 0, Catalog: state, Grant: grant,
				})
			}
		}
	}
	return rows
}

// OutputTurn resolves the host bindings and narrows the stock tool authority
// for one request. A record grant does not imply access to evidence windows.
type OutputTurn struct {
	Session, Agent, ScratchDir, OutputDir string
	Reach                                 toolreach.Request
}

// ResolveOutputSeed retains the stock program filter even when a model turn
// offers just a subset of the actor's tools.
func ResolveOutputSeed(ctx context.Context, s OutputSeed, scratch, output string) (OutputTurn, error) {
	if !s.Scratch {
		scratch = ""
	}
	turn := OutputTurn{Session: "coord", Agent: "coordinator", ScratchDir: scratch}
	if s.Grant == "ready" {
		turn.OutputDir = output
	}
	py, cls := PythonHostForClass(PythonHostInstalledProject, 1)
	var auth TurnAuthority
	var err error
	if s.Worker {
		turn.Session, turn.Agent = "worker", orchestration.ProfileImplementer
		auth, err = FreezeWorkerAuthority(ctx, WorkerState{ID: "output/worker", AgentID: turn.Agent, ToolProfile: "implement",
			Posture: api.SessionPostureBuild, ParentSessionMode: api.SessionModeAgent, BranchView: BranchMainGit,
			RootCount: 1, HasGit: true, PythonHost: py, PythonHostClass: cls, SessionScratchDir: scratch})
	} else {
		auth, err = FreezeTurnAuthority(ctx, CoordinatorState{ID: "output/coord", SessionMode: api.SessionModeAgent,
			Posture: api.SessionPostureBuild, RootCount: 1, ProjectChat: true, HasGit: true,
			PythonHost: py, PythonHostClass: cls, SessionScratchDir: scratch})
	}
	if err != nil {
		return OutputTurn{}, err
	}
	var offered []string
	if s.Command {
		offered = append(offered, "command")
	}
	if s.Python {
		offered = append(offered, "python")
	}
	if s.Record || s.Window {
		offered = append(offered, "recall")
	}
	schemas := make(map[string]map[string]any, len(offered))
	for _, name := range offered {
		if !slices.Contains(auth.Reader.Offered(), name) || auth.Reach.Status(name) != toolreach.Callable {
			return OutputTurn{}, fmt.Errorf("%s cannot offer %s in %v", turn.Agent, name, auth.Reader.Offered())
		}
		schemas[name] = auth.Schemas[name]
	}
	if s.Record || s.Window {
		stock, _ := schemas["recall"]["properties"].(map[string]any)
		props := map[string]any{}
		for name, allowed := range map[string]bool{"record": s.Record, "query": s.Window, "window": s.Window} {
			if !allowed {
				continue
			}
			if stock[name] == nil || !auth.Reach.AcceptsField("recall", name) {
				return OutputTurn{}, fmt.Errorf("%s cannot request recall.%s", turn.Agent, name)
			}
			props[name] = stock[name]
		}
		schemas["recall"] = map[string]any{"type": "object", "properties": props}
	}
	turn.Reach = toolreach.Offered(offered).WithPrograms(auth.ProgramReach).
		WithRecallViews(map[string]bool{"job.output": s.Record && auth.Reach.RecallViewAllowed("job.output")}).
		WithSchemas(schemas)
	return turn, nil
}
