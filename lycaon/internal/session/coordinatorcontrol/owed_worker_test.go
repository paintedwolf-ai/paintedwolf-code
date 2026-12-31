package coordinatorcontrol

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type settledJob struct{ task *api.WorkerTask }

func (j settledJob) Get(string) (*api.WorkerTask, bool) {
	return j.task, j.task != nil
}

func (settledJob) ParentGeneration(context.Context, string) (int64, error) { return 0, nil }

func (j settledJob) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return j.task, true, nil
}

// One notice stands for every round of a worker that its session was not shown.
// Whatever the worker ran as, the notice carries the standing read with those
// rounds, and its text names each of them.
func TestAWorkerNoticeNamesItsStandingAndEarlierRounds(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1},
		prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Offered: []string{}, Declared: true})
	testutil.FailErr(t, "describe the reader", err)
	templates := map[anchor.ID]string{
		anchor.WorkerTaskFinished: "coordinator-worker-task-finished",
		anchor.LegFinished:        "coordinator-leg-finished",
	}
	number := regexp.MustCompile(`[0-9]+`)

	for source, task := range map[string]api.WorkerTask{
		"a round":               {ID: "job", Status: api.WorkerStatusComplete},
		"a leg":                 {ID: "job", Status: api.WorkerStatusComplete, LegID: "review"},
		"a leg without a round": {ID: "job", Status: api.WorkerStatusComplete, LegID: "review", Round: 74},
	} {
		results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Digests: workeroutcomes.NewDigests(), Tasks: settledJob{&task}})
		results.SetResultNotices(func(context.Context, string) (*anchor.FinishedWorker, int, error) {
			if task.Round != 0 {
				return nil, 0, nil
			}
			return &anchor.FinishedWorker{Worker: "fixer", Round: 74, LegID: task.LegID, LegStatus: "complete"}, 1, nil
		})
		owed := &Owed{Results: results, Digests: workeroutcomes.NewDigests(), Task: func(context.Context, string) (*api.WorkerTask, bool, error) { return &task, true, nil }}
		for kind, standing := range map[owedresults.Kind]workerstate.ResultStanding{
			owedresults.KindWorkerResult: workerstate.StandingComplete,
			// The row of a question has no result to read a standing from.
			owedresults.KindWorkerQuestion: workerstate.StandingNeedsCoordinator,
		} {
			for _, earlier := range [][]int{nil, {71}, {71, 72, 73}} {
				t.Run(fmt.Sprintf("%s/%s/%d earlier", source, kind, len(earlier)), func(t *testing.T) {
					entry := guidancedelivery.OwedEntry{EarlierRounds: earlier}
					entry.Kind, entry.SourceID, entry.Round = kind, task.ID, 74
					if kind == owedresults.KindWorkerResult {
						entry.Standing = standing
					}
					notice, err := owed.presentWorker(t.Context(), "session", entry)
					testutil.FailErr(t, "present the worker", err)
					if got := notice.Result["standing"]; got != string(standing) {
						t.Errorf("the notice carries the standing %v, want %q", got, standing)
					}
					for _, repeated := range []bool{false, true} {
						data := map[string]any{"worker_result": notice.Result, "suppress_group_action": repeated}
						prompts.MergeCoordinatorKickVarsForTools(data, reader)
						text, err := engine.RenderKick(t.Context(), reader, templates[notice.Anchor], data)
						testutil.FailErr(t, "render the notice", err)
						named := number.FindAllString(text, -1)
						for round := 71; round < 74; round++ {
							if slices.Contains(named, fmt.Sprint(round)) != slices.Contains(earlier, round) {
								t.Errorf("rounds %v are reported, round %d is wrong in:\n%s", earlier, round, text)
							}
						}
					}
				})
			}
		}
	}
}
