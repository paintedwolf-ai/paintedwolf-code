package promptrender

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type coordRep struct {
	state hoststate.CoordinatorState
	auth  hoststate.TurnAuthority
}

type workerRep struct {
	ws   hoststate.WorkerState
	auth hoststate.TurnAuthority
}

func runKicksAndInjectsMatrix(
	ctx context.Context,
	s *Stock,
	tracker *hoststate.CoverageTracker,
	sum *CartesianSummary,
) error {
	cReps, err := cachedCoordinatorReps()
	if err != nil {
		return err
	}
	wReps, err := cachedWorkerReps()
	if err != nil {
		return err
	}
	resolver, err := newNamedWorkerResolver(ctx, s)
	if err != nil {
		return err
	}

	if err := runAllKicksAndNudges(ctx, s, cReps, wReps, tracker, sum); err != nil {
		return err
	}
	parts, err := runTemplateSweeps(ctx, tracker, []templateSweep{
		func(ctx context.Context, part *CartesianSummary) error {
			return runCoordinatorInjectRenders(ctx, s, cReps, resolver, part)
		},
		func(ctx context.Context, part *CartesianSummary) error {
			return runWorkerInjectRenders(ctx, s, wReps, part)
		},
		func(ctx context.Context, part *CartesianSummary) error {
			return runGuidanceAndUtilityRenders(ctx, s, cReps, wReps, part)
		},
		func(ctx context.Context, part *CartesianSummary) error {
			return runGateFeedbackRenders(ctx, s, part)
		},
	})
	if err != nil {
		return err
	}
	mergeSummaries(sum, parts)
	return nil
}

func runAllKicksAndNudges(
	ctx context.Context,
	s *Stock,
	cReps []coordRep,
	wReps []workerRep,
	tracker *hoststate.CoverageTracker,
	sum *CartesianSummary,
) error {
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	if err != nil {
		return err
	}
	wfReg, err := workflowdef.RegistryFromDirs("")
	if err != nil {
		return err
	}
	// Kick renders share no keys with the other families; a sweep-local cache
	// is released once the sweep ends. Each family's renders and violations
	// are kept so the reach invariants read them instead of repeating them.
	sum.Kicks = map[string]*KickFamily{}
	var current *KickFamily
	sweep := newKickSweep(s, anchorReg, hoststate.NewRenderCache(), func(v string) {
		sum.Violations = append(sum.Violations, v)
		current.Violations = append(current.Violations, v)
	})
	sweep.reportI14 = func(v string) {
		sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, v)
	}
	family := func(name string, run func() error) error {
		current = &KickFamily{}
		sum.Kicks[name] = current
		before := sweep.rendered
		err := run()
		current.Rendered = sweep.rendered - before
		return err
	}
	if err := family(kickFamilyCoordinator, func() error {
		return sweep.parallelCoordinatorKicks(ctx, tracker, anchorReg, informKickIDs(anchorReg, "coordinator-", "session-agent-enabled"), cReps)
	}); err != nil {
		return err
	}
	if err := family(kickFamilyWorker, func() error {
		return sweep.workerKicks(ctx, anchorReg, workerKickIDs(anchorReg), wReps)
	}); err != nil {
		return err
	}
	pairs, err := cachedCoordinatorPairs()
	if err != nil {
		return err
	}
	if err := family(kickFamilyPhase, func() error { return sweep.phaseKicks(ctx, wfReg, anchorReg, pairs) }); err != nil {
		return err
	}
	sum.KickAndNudgeCount += sweep.rendered
	return nil
}

func runCoordinatorInjectRenders(
	ctx context.Context,
	s *Stock,
	cReps []coordRep,
	resolver *namedWorkerResolver,
	sum *CartesianSummary,
) error {
	engine := s.Engine()
	injRenderer := prompts.NewInjectRenderer(engine)
	now := time.Date(2026, 8, 1, 14, 0, 0, 0, time.UTC)
	jobsBoth := []bgprocess.JobSnapshot{
		{Handle: "cmd-run", Mode: bgprocess.JobModeAwaited, OriginTool: "command", StartedAt: now.Add(-30 * time.Second), Timeout: 2 * time.Minute, Stages: []hostcmd.StageResult{{Command: "git status"}}},
		{Handle: "cmd-exit", Mode: bgprocess.JobModeBackground, OriginTool: "command", StartedAt: now.Add(-2 * time.Minute), Exited: true, ExitCode: 1, Refusals: new(2)},
		{Handle: "cmd-clean", Mode: bgprocess.JobModeBackground, OriginTool: "command", StartedAt: now.Add(-1 * time.Minute), Exited: true, ExitCode: 0, Refusals: new(0)},
		{Handle: "cmd-lost", Mode: bgprocess.JobModeBackground, OriginTool: "command", StartedAt: now.Add(-1 * time.Minute), Exited: true, ExitCode: 1},
	}

	workerStates, err := workerStateRows()
	if err != nil {
		return err
	}
	firstOfReader := map[int]bool{}
	for _, i := range distinctReaderIndexes(len(cReps), func(i int) prompts.Reader { return cReps[i].auth.Reader }) {
		firstOfReader[i] = true
	}
	for idx, cr := range cReps {
		resolveNamed := resolver.forCoordinatorState(cr.state)

		// command-jobs: running and exited; exited only; running only.
		jobSets := [][]bgprocess.JobSnapshot{jobsBoth, jobsBoth[1:], jobsBoth[:1]}
		// Live jobs project their control tools onto the turn.
		jobAuth, err := hoststate.FreezeTurnAuthorityWithResources(ctx, cr.state, toolcontract.ResourcePresence{CommandJobs: true})
		if err != nil {
			return err
		}
		for jIdx, jobs := range jobSets {
			if jIdx > 0 && !firstOfReader[idx] {
				continue
			}
			cmdBlock := inject.RenderCommandJobsBlock(ctx, injRenderer, jobAuth.Reader, jobAuth.Schemas["wait"], "sess-inj", jobs, now, "coordinator")
			if cmdBlock != "" {
				sum.InjectAndGuidanceCount++
				lbl := "inject/command-jobs (" + cr.state.ID + ")"
				viols := checkClaimsOnce(s, lbl, cmdBlock, jobAuth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
				sum.Violations = append(sum.Violations, viols...)
				sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyRender(lbl, cmdBlock, cr.state, jobAuth, viols)...)
			}
		}

		// turn-state (rich workers and minimal).
		tsInputs := []inject.TurnStateInjectInput{
			{
				Reader: cr.auth.Reader, ProgressSnapshot: "- [ ] step 1", ProgressMissing: false, VerifyRequired: true,
				WorkersOmitted: 2,
				Workers: workerroster.Roster{Rows: []workerroster.Row{
					{
						Name: "w-deliv", Agent: "implementer", ScopeMode: "write", WorkspaceState: api.WorkerRosterWorkspaceStateRetained,
						State: api.WorkerStateDelivered, About: "Fix bug",
						Result:       &workerroster.Result{Handle: "res-1", Status: "complete", Disposition: string(api.WorkerResultShelved)},
						ShelveReason: "superseded",
						Changed:      workerroster.Paths{Shown: []string{"a.go", "b.go"}, Omitted: 1},
						Read:         workerroster.Paths{Shown: []string{"a.go", "c.go"}, Omitted: 1},
					},
					{Name: "w-ask", Agent: "repo-researcher", State: api.WorkerStateAsking, Question: "Use v2?"},
					{Name: "w-fail", Agent: "implementer", State: api.WorkerStateFailed, Reason: workerstate.ReasonNoReport},
					{Name: "w-parked-sub", Agent: "implementer", State: api.WorkerStateWorking, Reason: workerstate.ReasonParked, ParkedReason: "awaiting input"},
					{Name: "w-parked", Agent: "implementer", State: api.WorkerStateWorking, Reason: workerstate.ReasonParked},
					{Name: "w-idle", Agent: "implementer", State: api.WorkerStateIdle},
				}}.Vars(),
			},
			{
				Reader: cr.auth.Reader, ProgressMissing: true, VerifyRequired: false, WorkersOmitted: 1,
				Workers: nil,
			},
			{
				Reader: cr.auth.Reader, WorkersOmitted: 0,
				Workers: workerroster.Roster{Rows: []workerroster.Row{{Name: "w-only", Agent: "implementer", State: api.WorkerStateWorking}}}.Vars(),
			},
			{
				Reader: cr.auth.Reader, WorkersOmitted: 1,
				Workers: workerroster.Roster{Rows: []workerroster.Row{{
					Name: "w-solo", Agent: "implementer", State: api.WorkerStateWorking, About: "Second round",
					Result:                 &workerroster.Result{Handle: "res-2", Disposition: "open"},
					ResultOps:              workerstate.DeriveResult(workerstate.Facts{Latest: &workerstate.Round{}}, workerstate.ResultFacts{Settled: true, Change: workerstate.ResultChangeOpen, Reviewable: true}),
					EarlierUnresolvedCount: 1,
					Changed:                workerroster.Paths{Shown: []string{"a.go"}},
					Read:                   workerroster.Paths{Shown: []string{"a.go"}},
				}}}.Vars(),
			},
		}
		// P9 axis: every unique operation set returned by workerstate.DeriveResult × earlier unresolved count (0, 1, 3).
		tsInputs = append(tsInputs, p9TurnStateMatrixInputs(cr.auth.Reader)...)
		tsInputs = append(tsInputs, inject.TurnStateInjectInput{Reader: cr.auth.Reader, Workers: workerStates})
		tsInputs = append(tsInputs, unreadableRosterInputs(cr.auth.Reader)...)
		tsInputs = append(tsInputs, instructableRosterInputs(cr.auth.Reader)...)
		for tIdx, tsIn := range tsInputs {
			if tIdx > 0 && !firstOfReader[idx] {
				continue
			}
			tsBlock, err := inject.RenderTurnStateBlock(ctx, injRenderer, "sess-ts", tsIn)
			if err != nil {
				return err
			}
			sum.InjectAndGuidanceCount++
			if tsBlock != "" {
				lbl := "inject/turn-state (" + cr.state.ID + ")"
				viols := checkClaimsOnce(s, lbl, tsBlock, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
				sum.Violations = append(sum.Violations, viols...)
				sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyRender(lbl, tsBlock, cr.state, cr.auth, viols)...)
			}
		}

		// blueprint inject (with and without frontmatter).
		if firstOfReader[idx] {
			bpViews := []*inject.BlueprintView{
				{Path: "docs/blueprints/release.md"},
				{
					Path: "docs/blueprints/release.md",
					Frontmatter: []inject.BlueprintField{
						{Key: "status", Value: "active"},
						{Key: "owner", Value: "platform"},
					},
				},
			}
			for _, bv := range bpViews {
				bpBlock, err := inject.RenderBlueprintInject(ctx, injRenderer, "sess-bp", bv)
				if err != nil {
					return err
				}
				if bpBlock != "" {
					sum.InjectAndGuidanceCount++
					lbl := "inject/blueprint (" + cr.state.ID + ")"
					viols := checkClaimsOnce(s, lbl, bpBlock, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
					sum.Violations = append(sum.Violations, viols...)
					sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyRender(lbl, bpBlock, cr.state, cr.auth, viols)...)
				}
			}
		}

		// board-orientation, source-changes, implement-spawn and transition,
		// once per distinct reader.
		if firstOfReader[idx] {
			if err := renderRemainingCoordInjectsForRep(ctx, s, injRenderer, cr, resolveNamed, now, idx == 0, sum); err != nil {
				return err
			}
		}
	}

	if err := renderActiveWorkflowInjectVariants(ctx, s, injRenderer, cReps, resolver, sum); err != nil {
		return err
	}
	return renderStructuralInjectVariants(ctx, s, injRenderer, cReps[0], sum)
}

// scanLimitedBoard is a board whose current scan assessment could not analyze
// everything it covered.
func scanLimitedBoard() api.BoardSnapshot {
	return api.BoardSnapshot{
		Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 10},
		Scans: &api.BoardScansSlice{CurrentAssessment: &api.BoardScanSummary{
			AssessmentID:   "pass-limited",
			WarningSummary: []api.ScanWarningSummary{{Kind: api.ScanWarningKind("timed_out"), Count: 1}},
		}},
	}
}

// folderReader gives reader one active project folder with its databases, which
// is what a live reader with a folder holds.
func folderReader(reader prompts.Reader) prompts.Reader {
	root := projectroot.RootRef{ID: "scanned", Label: "app", Variable: "app", Path: "/work/app", IsPrimary: true}
	rows, _ := prompts.WorkspaceRootRows([]projectroot.RootRef{root}, root.ID)
	rows[0]["database_root_generation"] = int64(1)
	rows[0]["database_candidate"] = prompts.DatabaseCandidate{
		FolderBinding: prompts.BindFolder(root, reader.ProfileID()), RootGeneration: 1, Operand: `"$db/app.db"`, Records: `"$db/records.db"`,
	}
	return reader.WithWorkspaceRoots(rows)
}

func renderRemainingCoordInjectsForRep(
	ctx context.Context,
	s *Stock,
	injRenderer *prompts.InjectRenderer,
	cr coordRep,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	now time.Time,
	first bool,
	sum *CartesianSummary,
) error {
	namedWorkers := make([]api.BoardWorker, packboard.MaxOrientationWorkers+2)
	for w := range namedWorkers {
		namedWorkers[w] = api.BoardWorker{
			Name: fmt.Sprintf("w%d", w+1), AgentType: "implementer", State: "working",
		}
	}
	snaps := []struct {
		snap   api.BoardSnapshot
		legend bool
	}{
		{
			legend: true,
			snap: api.BoardSnapshot{
				Repo:    api.RepoBrief{Languages: []string{"Go"}, FileCount: 42, Layout: api.RepoLayout{Files: []string{"cmd/main.go"}}},
				Workers: &api.BoardWorkersSlice{"workers": namedWorkers},
				OrientationRoots: []api.BoardOrientationRoot{
					{Label: "primary", Variable: "primary", IsPrimary: true, Brief: api.RepoBrief{Languages: []string{"Go"}, FileCount: 20, Layout: api.RepoLayout{Files: []string{"cmd/main.go"}}}, Truncated: true},
					{Label: "Secondary", Variable: "secondary", Brief: api.RepoBrief{Languages: []string{"Markdown"}, FileCount: 5, Layout: api.RepoLayout{Files: []string{"README.md"}}}, Truncated: false},
					{Label: "third", Brief: api.RepoBrief{Languages: []string{"YAML"}, FileCount: 2}},
				},
			},
		},
		{
			legend: false,
			snap:   api.BoardSnapshot{Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 10}},
		},
		{snap: scanLimitedBoard()},
	}
	for _, sb := range snaps {
		bText, err := inject.RenderBoardOrientationInject(ctx, injRenderer, folderReader(cr.auth.Reader), "sess-b", sb.snap, packboard.InjectScopeFull, false, sb.legend, now)
		if err != nil {
			return err
		}
		sum.InjectAndGuidanceCount++
		if bText != "" {
			lbl := "inject/board-orientation (" + cr.state.ID + ")"
			viols := checkClaimsOnce(s, lbl, bText, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
			sum.Violations = append(sum.Violations, viols...)
			sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyRender(lbl, bText, cr.state, cr.auth, viols)...)
		}
	}
	// The inventory_at branch has no producer input in the snapshot renderer.
	if first {
		invText, err := injRenderer.RenderWithReader(ctx, cr.auth.Reader, "board-orientation", map[string]any{
			"pack_sentinel": inject.BoardOrientationInjectSentinel,
			"inventory_at":  "14:00 UTC",
			"lines":         []map[string]any{{"text": "Inventory fresh."}},
		})
		if err != nil {
			return err
		}
		sum.InjectAndGuidanceCount++
		viols := checkClaimsOnce(s, "inject/board-orientation-inv", invText, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
		sum.Violations = append(sum.Violations, viols...)
	}

	// source-changes (rich + minimal, only when folders are attached)
	if cr.state.RootCount > 0 {
		fileHandle := "source_change#1"
		var gitLines []inject.SourceGitLine
		if cr.state.HasGit || cr.state.HasAnyGitRoot {
			gitLines = []inject.SourceGitLine{
				{Handle: "source_change#2", Root: "@secondary", Kind: "checkout", FromRef: "main", ToRef: "feat", FromCommit: "111", ToCommit: "222", Detail: "switch", At: "14:00 UTC"},
				{Kind: "commit", FromRef: "feat", ToRef: "feat", ToCommit: "333", At: "14:01 UTC"},
				{Kind: "reset", At: "14:02 UTC"},
			}
		}
		scBriefs := []inject.SourceChangeBrief{
			{
				Truncated: true, OwnTruncated: true, OtherFiles: 5, OtherEffects: 9,
				Files: []inject.SourceChangeFile{
					{Handle: fileHandle, Path: "a.go", Actor: "agent", Detail: "w1", Op: "modify", At: "14:00 UTC", Effects: 3, WorkingSet: true},
					{Path: "b.go", Actor: "external", Op: "create", At: "14:01 UTC", Effects: 1, WorkingSet: false, DuringYourCommand: true},
				},
				Git: gitLines,
			},
			{
				OwnTruncated: true,
				Files:        []inject.SourceChangeFile{{Path: "only.go", Actor: "user", Op: "modify", At: "14:00 UTC", Effects: 1, WorkingSet: true}},
			},
			{
				OtherFiles: 2, OtherEffects: 2, OtherWorkingSet: true,
				Files: []inject.SourceChangeFile{{Path: "seen.go", Actor: "user", Op: "modify", At: "14:00 UTC", Effects: 1, WorkingSet: true}},
			},
			{
				Files: []inject.SourceChangeFile{{Handle: fileHandle, Path: "made.go", Actor: "external", Op: "create", At: "14:00 UTC", Effects: 2, DuringYourCommand: true}},
			},
			{Unread: true},
		}
		// Each shape also stands with part of the record unread.
		for _, br := range slices.Clone(scBriefs) {
			br.Unread = true
			scBriefs = append(scBriefs, br)
		}
		for _, br := range scBriefs {
			scText := inject.RenderSourceChangesBlock(ctx, injRenderer, cr.auth.Reader, "sess-sc", br)
			if scText != "" {
				sum.InjectAndGuidanceCount++
				viols := checkClaimsOnce(s, "inject/source-changes ("+cr.state.ID+")", scText, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
				sum.Violations = append(sum.Violations, viols...)
			}
		}
	}

	// implement-spawn: an empty or a filled project, with the turn's workers and
	// with those of them that run no installed program.
	rosters := [][]string{cr.state.SpawnAllowlist}
	if readers := prompts.ReadOnlyAgents(cr.state.SpawnAllowlist); len(readers) > 0 && len(readers) < len(cr.state.SpawnAllowlist) {
		rosters = append(rosters, readers)
	}
	for _, allowlist := range rosters {
		for _, emptyRepo := range []bool{false, true} {
			spText, err := inject.RenderImplementSpawnInject(ctx, injRenderer, "sess-sp", allowlist, spawn.MaxInFlightTaskWorkers, cr.auth.Reader, emptyRepo)
			if err != nil {
				return err
			}
			if spText != "" {
				sum.InjectAndGuidanceCount++
				viols := checkClaimsOnce(s, "inject/implement-spawn ("+cr.state.ID+")", spText, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
				sum.Violations = append(sum.Violations, viols...)
			}
		}
	}

	for _, tr := range modeTransitionsInto(cr.state) {
		occ := map[string]any{}
		if err := prompts.MergeCoordinatorPromptVars(cr.state.TurnProfile.SurfaceID, prompts.ExecutionModePromptTransition{
			ExecutionModePrevious: tr.ExecutionModePrevious,
			ExecutionModeEntered:  tr.ExecutionModeEntered,
			ExecutionModeLeft:     tr.ExecutionModeLeft,
			DirectWorkReturns:     cr.state.DirectWorkReturns,
		}, "", occ); err != nil {
			return err
		}
		if msg := checkDirectWorkReturnsInput(cr.state.DirectWorkReturns, "inject/transition ("+cr.state.ID+")", occ); msg != "" {
			sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, msg)
		}
		trText, err := anchor.RenderInformWithReader(ctx, anchor.InjectTransition, anchor.MatchContext{Surface: "coordinator", SessionID: "sess-tr"}, injRenderer, cr.auth.Reader, occ)
		if err != nil {
			return err
		}
		sum.InjectAndGuidanceCount++
		if strings.TrimSpace(trText) != "" {
			viols := checkClaimsOnce(s, "inject/transition ("+cr.state.ID+")", trText, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
			sum.Violations = append(sum.Violations, viols...)
			sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyRender("inject/transition ("+cr.state.ID+")", trText, cr.state, cr.auth, viols)...)
		}
	}
	return nil
}

// modeTransitionsInto computes, for st's surface, the transition the host
// injects after each prior execution-mode family, and on an active run after
// each mode a phase entry can force.
func modeTransitionsInto(st hoststate.CoordinatorState) []surface.TransitionVars {
	current := surfacecatalog.ExecutionMode(st.TurnProfile.SurfaceID)
	families := []string{"", surfacecatalog.ExecutionModeInvestigate, surfacecatalog.ExecutionModeOrchestrate, surfacecatalog.ExecutionModeWrapup}
	causes := [][]surface.ModeTransitionCause{nil}
	if st.RunContext.RunID != "" {
		for _, mode := range families {
			if workflowdef.IsForceExecutionMode(mode) {
				causes = append(causes, []surface.ModeTransitionCause{{Kind: surface.ModeTransitionCausePhaseHook, Mode: mode}})
			}
		}
	}
	var out []surface.TransitionVars
	for _, previous := range families {
		for _, c := range causes {
			if tr := surface.ComputeModeTransition(previous, current, c); inject.ShouldRenderTransitionInject(tr) {
				out = append(out, tr)
			}
		}
	}
	return out
}
