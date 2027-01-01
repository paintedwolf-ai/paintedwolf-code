package recovery

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

const (
	owedModeEnv     = "PW_OWED_MODE"
	owedDirEnv      = "PW_OWED_DIR"
	owedAtEnv       = "PW_OWED_AT"
	owedScenarioEnv = "PW_OWED_SCENARIO"
)

// owedScenario is one way a finish can meet its session. With another
// deliverer, a person's prompt opens a turn while the finish starts one.
type owedScenario struct {
	kind    owedKind
	state   owedState
	another bool
}

func (s owedScenario) String() string {
	return fmt.Sprintf("%s/%s/%t", s.kind, s.state, s.another)
}

func owedScenarios() []owedScenario {
	var all []owedScenario
	for _, kind := range []owedKind{owedWorker, owedQuestion, owedScan, owedWatch} {
		for _, state := range []owedState{owedIdle, owedBusy, owedWaiting} {
			all = append(all, owedScenario{kind, state, false}, owedScenario{kind, state, true})
		}
	}
	return all
}

// owedTables are the tables whose commits carry a finish to its session. A
// kill at another commit leaves the same facts as one at its neighbour.
var owedTables = []string{"owed_results", "worker_jobs", "worker_results", "worker_decisions", "code_scans", "wait_leases", "prompt_submissions", "turns", "session_entries", "watch_query_subscriptions", "watch_query_deliveries"}

func writesTo(point string, tables ...string) bool {
	return slices.ContainsFunc(strings.Fields(point), func(op string) bool {
		table, _, _ := strings.Cut(op, ":")
		return slices.Contains(tables, table)
	})
}

// claimRenewal is the commit that extends a worker's claim. It comes by the
// clock, and a kill at it leaves the same facts as one at the commit before it,
// so it is never a planned kill.
const claimRenewal = "history_storage_clock:update worker_jobs:update"

// owedPoints are the commits between which a finish is on its way: from the
// one before the session is owed it to the one after it was shown.
func owedPoints(points []string, kind owedKind) []string {
	carrying := slices.DeleteFunc(slices.Clone(points), func(point string) bool {
		label, _, _ := strings.Cut(point, " #")
		return label == claimRenewal || !writesTo(point, owedTables...)
	})
	isRow := func(point string) bool { return writesTo(point, "owed_results") }
	opened := slices.IndexFunc(carrying, isRow)
	if opened < 0 {
		return nil
	}
	shown := opened + 1 + slices.IndexFunc(carrying[opened+1:], isRow)
	if kind == owedWatch {
		// The fire is owed after the worker's end, which may be shown before it.
		for i, point := range carrying {
			if isRow(point) {
				shown = i
			}
		}
	}
	return carrying[max(opened-1, 0):min(shown+2, len(carrying))]
}

// callPoints are the steps of the worker's calls before its finish is owed: each
// call starts, settles, and has its result stored.
func callPoints(points []string) []string {
	var steps []string
	settled := false
	for _, point := range points {
		switch {
		case writesTo(point, "owed_results"):
			return steps
		case writesTo(point, "invocation_receipts"):
			settled = strings.Contains(point, "invocation_receipts:update")
			steps = append(steps, point)
		case settled && strings.Contains(point, "messages:insert"):
			settled = false
			steps = append(steps, point)
		}
	}
	return nil
}

// killed is whether the sweep kills the scenario. What the session does decides
// how a finish is shown; the kind of work decides only which write opens it.
func (s owedScenario) killed() bool {
	return s.kind == owedWorker || s.state == owedIdle && !s.another
}

// Killed at any commit that carries a finish to its session, whatever the
// session was doing, the next start shows the finish once, in a turn the model
// answers, and the start after that adds nothing.
func TestFinishReachesItsSessionOnceAcrossKills(t *testing.T) {
	scenario := os.Getenv(owedScenarioEnv)
	for _, known := range owedScenarios() {
		if known.String() != scenario {
			continue
		}
		if os.Getenv(owedModeEnv) == "turn" {
			runOwedChild(t, known, os.Getenv(owedDirEnv), os.Getenv(owedAtEnv))
		}
		runOwedBootChild(t, known, os.Getenv(owedDirEnv))
		return
	}

	type run struct {
		scenario   owedScenario
		point, dir string
		kill, boot crashChild
		err        error
	}
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	all := func(runs []*run) {
		var wg sync.WaitGroup
		for _, r := range runs {
			r.dir = t.TempDir()
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				if r.kill, r.err = runOwedProcess("turn", r.scenario, r.dir, r.point); r.err != nil {
					return
				}
				if r.kill.code == crashExit || r.kill.code == finishedExit {
					r.boot, r.err = runOwedProcess("boot", r.scenario, r.dir, "")
				}
			})
		}
		wg.Wait()
	}
	check := func(t *testing.T, r *run) {
		testutil.FailErr(t, "run children", r.err)
		if r.kill.code != crashExit && r.kill.code != finishedExit {
			t.Fatalf("turn child exited %d\n%s", r.kill.code, r.kill.output)
		}
		if r.boot.code != 0 {
			t.Fatalf("boot child exited %d\n%s", r.boot.code, r.boot.output)
		}
		session, err := os.ReadFile(filepath.Join(r.dir, crashSession))
		testutil.FailErr(t, "read session id", err)
		for _, name := range []string{crashBoot1, crashBoot2} {
			var dump storeDump
			readCrashJSON(t, filepath.Join(r.dir, name), &dump)
			checkOwedShownOnce(t, dump, string(session), r.scenario.kind, r.kill.code == crashExit)
		}
	}

	var clean []*run
	for _, scenario := range owedScenarios() {
		clean = append(clean, &run{scenario: scenario})
	}
	all(clean)
	var killed []*run
	for _, r := range clean {
		t.Run(r.scenario.String()+"/uninterrupted", func(t *testing.T) { check(t, r) })
		if !r.scenario.killed() {
			continue
		}
		points := readCommitPoints(t, r.dir)
		planned := owedPoints(points, r.scenario.kind)
		if r.scenario == (owedScenario{owedWorker, owedIdle, false}) {
			calls := callPoints(points)
			if len(calls) < 6 {
				t.Errorf("the worker's read and its report have %d steps: %v", len(calls), calls)
			}
			planned = append(calls, planned...)
		}
		for _, point := range planned {
			killed = append(killed, &run{scenario: r.scenario, point: point})
		}
	}
	all(killed)
	reached := map[string]int{}
	for _, r := range killed {
		t.Run(r.scenario.String()+"/"+r.point, func(t *testing.T) { check(t, r) })
		if r.kill.code == crashExit {
			reached[r.scenario.String()]++
		}
	}
	for _, scenario := range owedScenarios() {
		// The finish and the message that shows it are at least two commits.
		if scenario.killed() && reached[scenario.String()] < 2 {
			t.Errorf("%s was killed at %d commits", scenario, reached[scenario.String()])
		}
	}
	t.Logf("%d kills: %v", len(killed), reached)
}

func runOwedProcess(mode string, scenario owedScenario, dir, killAt string) (crashChild, error) {
	return runChildTest("TestFinishReachesItsSessionOnceAcrossKills", mode+" at "+killAt,
		owedModeEnv+"="+mode, owedScenarioEnv+"="+scenario.String(), owedDirEnv+"="+dir, owedAtEnv+"="+killAt)
}

// runOwedChild lets one finish meet its session on dir, and exits at the named
// commit or once the session has been shown it.
func runOwedChild(t *testing.T, scenario owedScenario, dir, killAt string) {
	tracer := newCommitTracer(t, killAt, filepath.Join(dir, crashLog))
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	model := newOwedModel(scenario.kind, scenario.state)
	h := wiring.BuildForTestAt(t, dir, model.options(wiring.WithStoreCommitObserver(tracer.observe))...)
	h.Start(t)
	session := startOwedWork(t, h, model)
	testutil.FailErr(t, "record session", os.WriteFile(filepath.Join(dir, crashSession), []byte(session), 0o600))
	tracer.armed.Store(true)
	model.work.Open()
	if scenario.another {
		if scenario.state == owedBusy {
			model.turn.Open()
		}
		_, err := h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), session, "What did you find?")
		testutil.FailErr(t, "prompt beside the finish", err)
	}
	if scenario.state == owedBusy {
		testutil.WaitFor(t, "the finish commits beside the open turn", func() bool {
			all, _ := owedCounts(t, h, session)
			return all > 0
		})
		model.turn.Open()
	}
	waitForOwedShown(t, h, session, scenario.kind.last())
	tracer.armed.Store(false)
	os.Exit(finishedExit)
}

func runOwedBootChild(t *testing.T, scenario owedScenario, dir string) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	session, err := os.ReadFile(filepath.Join(dir, crashSession))
	testutil.FailErr(t, "read session id", err)
	for _, name := range []string{crashBoot1, crashBoot2} {
		t.Run(name, func(t *testing.T) {
			model := newOwedModel(scenario.kind, scenario.state)
			model.work.Open()
			model.turn.Open()
			h := wiring.BuildForTestAt(t, dir, model.options()...)
			left := owedBeforeStart(t, h, string(session))
			h.Start(t)
			continueOwed(t, h, string(session), scenario.kind.last(), left)
		})
		writeCrashJSON(t, filepath.Join(dir, name), dumpStore(t, filepath.Join(dir, crashStore)))
	}
}
