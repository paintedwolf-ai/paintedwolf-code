package promptrender

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/editorturn"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func runGuidanceAndUtilityRenders(
	ctx context.Context,
	s *Stock,
	cReps []coordRep,
	wReps []workerRep,
	sum *CartesianSummary,
) error {
	engine := s.Engine()
	gr := prompts.NewGuidanceRenderer(engine)
	ur := prompts.NewUtilityPromptRenderer(engine)
	zeroAuth := zeroToolAuthority(utilitySessionBaseAuthority(cReps))

	// RenderWithReach templates across Coordinator and Worker Reach projections and narrowed recall schema.
	reachAuths, err := collectDistinctReachAuthorities(s, cReps, wReps)
	if err != nil {
		return err
	}
	for _, ra := range reachAuths {
		if err := renderReachBoundGuidance(ctx, s, gr, ra.label, ra.auth, sum); err != nil {
			return err
		}
	}

	if err := renderEditorActionPrompts(ctx, s, gr, wReps, sum); err != nil {
		return err
	}

	// Structural guidance fragments carry zero-tool authority.
	if err := renderStructuralGuidanceVariants(ctx, s, gr, zeroAuth, sum); err != nil {
		return err
	}

	// Zero-tool utility prompts must make zero callable tool claims.
	return renderZeroToolUtilityPrompts(ctx, s, ur, zeroAuth, sum)
}

type labeledAuth struct {
	label string
	auth  hoststate.TurnAuthority
}

func collectDistinctReachAuthorities(s *Stock, cReps []coordRep, wReps []workerRep) ([]labeledAuth, error) {
	var out []labeledAuth
	for _, i := range distinctReaderIndexes(len(cReps), func(i int) prompts.Reader { return cReps[i].auth.Reader }) {
		out = append(out, labeledAuth{label: cReps[i].state.ID, auth: cReps[i].auth})
	}
	for _, i := range distinctReaderIndexes(len(wReps), func(i int) prompts.Reader { return wReps[i].auth.Reader }) {
		out = append(out, labeledAuth{label: wReps[i].ws.ID, auth: wReps[i].auth})
	}
	// Narrowed recall and overlay projections no stock state produces, so the
	// recall and overlay guidance branches that read those facts render.
	if len(cReps) > 0 {
		baseAuth := cReps[0].auth
		for _, cr := range cReps {
			if cr.state.RootCount >= 1 && cr.state.SessionMode == api.SessionModeAgent && cr.state.Posture == api.SessionPostureBuild {
				baseAuth = cr.auth
				break
			}
		}
		var readerErr error
		mkSyntheticReachAuth := func(offered []string, metas []tools.ToolMeta, schemas map[string]map[string]any) hoststate.TurnAuthority {
			a := baseAuth
			a.Offered = offered
			a.Metas = metas
			a.Schemas = schemas
			a.PostLoadSchemas = nil
			a.Plan = toolsurface.Compile(offered, nil)
			a.Reach = toolreach.Offered(offered).WithSchemas(schemas)
			r, rErr := prompts.NewReader(prompts.HostFacts{
				Profiles:  s.Profiles,
				Schemas:   s.Schemas,
				RootCount: 1,
				HasGit:    true,
			}, prompts.TurnProjection{
				ProfileID:        prompts.CoordinatorProfileID,
				Plan:             a.Plan,
				Offered:          offered,
				ProjectedSchemas: schemas,
			})
			if rErr != nil {
				readerErr = rErr
			}
			a.Reader = r
			return a
		}
		partialRecallSchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"history": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"after_ord":   map[string]any{"type": "integer"},
						"through_ord": map[string]any{"type": "integer"},
					},
				},
			},
		}
		narrowAuth := mkSyntheticReachAuth(
			[]string{"recall"},
			[]tools.ToolMeta{{Name: "recall", Description: "Recall session history.", ArgsSchema: partialRecallSchema}},
			map[string]map[string]any{"recall": partialRecallSchema},
		)
		out = append(out, labeledAuth{label: "recall-history-only-no-record-no-query", auth: narrowAuth})

		recordNoQuerySchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"history": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"after_ord":   map[string]any{"type": "integer"},
						"through_ord": map[string]any{"type": "integer"},
						"search":      map[string]any{"type": "string"},
						"message_id":  map[string]any{"type": "string"},
						"offset":      map[string]any{"type": "integer"},
						"format":      map[string]any{"type": "string", "enum": []any{"prose", "record"}},
					},
				},
			},
		}
		recOnlyAuth := mkSyntheticReachAuth(
			[]string{"recall"},
			[]tools.ToolMeta{{Name: "recall", Description: "Recall history.", ArgsSchema: recordNoQuerySchema}},
			map[string]map[string]any{"recall": recordNoQuerySchema},
		)
		out = append(out, labeledAuth{label: "recall-record-without-query", auth: recOnlyAuth})

		previewMeta, _ := s.Schemas.ToolMeta("preview_overlay")
		instructMeta, _ := s.Schemas.ToolMeta("instruct_worker")
		previewNoPromote := mkSyntheticReachAuth(
			[]string{"preview_overlay", "instruct_worker"},
			[]tools.ToolMeta{
				{Name: "preview_overlay", Description: previewMeta.Description, ArgsSchema: previewMeta.ArgsSchema},
				{Name: "instruct_worker", Description: instructMeta.Description, ArgsSchema: instructMeta.ArgsSchema},
			},
			map[string]map[string]any{"preview_overlay": previewMeta.ArgsSchema, "instruct_worker": instructMeta.ArgsSchema},
		)
		out = append(out, labeledAuth{label: "preview-and-instruct-without-promote", auth: previewNoPromote})
		if readerErr != nil {
			return nil, readerErr
		}
	}
	return out, nil
}

func renderReachBoundGuidance(
	ctx context.Context,
	s *Stock,
	gr *prompts.GuidanceRenderer,
	stateLabel string,
	auth hoststate.TurnAuthority,
	sum *CartesianSummary,
) error {
	mints := auth.Reader.Mints()
	var evHandles, readHandles12, readHandles3 []string
	readHandle1 := ""
	if mints["read"] {
		readHandle1 = "read#1"
		readHandles12 = []string{"read#1", "read#2"}
		readHandles3 = []string{"read#3"}
		evHandles = append(evHandles, "read#1")
	}
	if mints["grep"] {
		evHandles = append(evHandles, "grep#2")
	}
	readRelation, _ := recordrelations.Lookup("worker_rounds")
	cases := []struct {
		ref  string
		data map[string]any
	}{
		{"compaction/command-exchange-reference", map[string]any{"command": "git status", "exit_code": 0, "message_id": "m-1"}},
		{"compaction/tool-result-reference", map[string]any{"tool": "command", "evidence_handles": evHandles, "outcome": "completed", "message_id": "m-2"}},
		{"compaction/context-trimmed", nil},
		{"compaction/continuation-record", map[string]any{
			"level": "references", "omitted_from_ord": 1, "omitted_through_ord": 10, "through_ord": 12, "summary_through_ord": 8,
			"compacted_sources": []map[string]any{
				{"tool": "command", "handles": readHandles12, "message_id": "m-1", "command": `"cat -n a.go"`, "exit_code": "1", "verdict": "pass", "program_state": "exited", "stop_code": "NONE"},
				{"tool": "", "handles": readHandles3, "message_id": "m-4"},
				{"tool": "command", "handles": nil, "message_id": "m-2", "conclusion": `"ok"`},
				{"tool": "", "handles": nil, "message_id": "m-3"},
			},
			"reference_only":  true,
			"sources_omitted": 2,
		}},
		{"compaction/continuation-record", map[string]any{
			"level": "references", "omitted_through_ord": 0, "through_ord": 12, "sources_omitted": 1,
		}},
		{"compaction/continuation-record", map[string]any{
			"level": "references", "omitted_through_ord": 0, "through_ord": 0,
		}},
		{"compaction/continuation-record", map[string]any{
			"level": "summary", "through_ord": 12, "summary_through_ord": 8,
			"facts": []string{"Fact A"}, "completed": []string{"Step 1"},
			"reacquire": []string{"Re-read a.go"},
			"compacted_sources": []map[string]any{
				{"tool": "command", "handles": readHandles12, "message_id": "m-1", "command": `"go test ./..."`, "exit_code": "0", "verdict": "passed", "program_state": "completed", "stop_code": "NONE"},
				{"tool": "", "handles": readHandles3, "message_id": "m-2"},
				{"tool": "command", "handles": nil, "message_id": "m-3", "conclusion": `"checks passed"`},
				{"tool": "", "handles": nil, "message_id": "m-4"},
			},
			"sources_omitted": 3,
		}},
		{"compaction/continuation-record", map[string]any{
			"level": "summary", "through_ord": 10, "summary_through_ord": 10, "reference_only": false,
		}},
		{"compaction/continuation-record", map[string]any{
			"level": "summary", "through_ord": 0, "summary_through_ord": 0, "reference_only": false,
		}},
		{"enrich/overlay-rebase-conflict", map[string]any{"overlay_id": "ov-1", "worker": "impl-1", "conflict_paths": []string{"a.go", "b.go"}}},
		{"recall/body-missing", map[string]any{"handle": readHandle1, "message_id": "m-1", "after_ord": 1, "through_ord": 2}},
		{"recall/history-continuation", map[string]any{"after_ord": 5, "through_ord": 10}},
		{"recall/record-request", map[string]any{"message_id": "m-1", "after_ord": 1, "through_ord": 2}},
		{"utility/command-output-omitted", map[string]any{"unchecked": false, "complete": true, "omitted_lines": "200", "omitted_size": "8 KB", "total_lines": 400, "total_bytes": "16,384", "output_path": "$output/cmd.stdout", "quoted_output_path": "\"$output/cmd.stdout\"", "next_line": 101, "end_line": 200, "read_command": ""}},
		{"utility/command-output-omitted", map[string]any{"unchecked": false, "complete": true, "omitted_lines": "200", "omitted_size": "8 KB", "total_lines": 400, "total_bytes": "16,384", "output_path": "$output/cmd.stdout", "quoted_output_path": "\"$output/cmd.stdout\"", "next_line": 101, "end_line": 200, "read_command": recordrelations.ReadRowCommand(readRelation, "worker-1", int64(5))}},
		{"utility/command-output-omitted", map[string]any{"unchecked": false, "complete": false, "omitted_lines": "200", "omitted_size": "8 KB", "total_lines": 400, "total_bytes": "16,384", "output_path": "$output/cmd.stdout", "quoted_output_path": "\"$output/cmd.stdout\"", "next_line": 101, "end_line": 200, "read_command": ""}},
		{"utility/command-output-omitted", map[string]any{"unchecked": false, "complete": false, "omitted_lines": "200", "omitted_size": "8 KB", "total_lines": 400, "total_bytes": "16,384", "output_path": "$output/cmd.stdout", "quoted_output_path": "\"$output/cmd.stdout\"", "next_line": 101, "end_line": 200, "read_command": recordrelations.ReadRowCommand(readRelation, "worker-1", int64(5))}},
		{"utility/command-output-omitted", map[string]any{"unchecked": true, "complete": false, "omitted_lines": "200", "omitted_size": "8 KB", "total_lines": 400, "total_bytes": "16,384", "output_path": "$output/cmd.stdout", "quoted_output_path": "\"$output/cmd.stdout\"", "next_line": 101, "end_line": 200, "read_command": ""}},
		{"utility/command-output-omitted", map[string]any{"unchecked": false, "complete": false, "omitted_lines": "0", "omitted_size": "0 bytes", "total_lines": 400, "total_bytes": "16,384", "output_path": "$output/cmd.stdout", "quoted_output_path": "\"$output/cmd.stdout\"", "next_line": 0, "end_line": 0, "read_command": ""}},
		{"utility/command-output-omitted", map[string]any{"unchecked": true, "complete": false, "omitted_lines": "0", "omitted_size": "0 bytes", "total_lines": 400, "total_bytes": "16,384", "output_path": "$output/cmd.stdout", "quoted_output_path": "\"$output/cmd.stdout\"", "next_line": 0, "end_line": 0, "read_command": ""}},
	}
	for _, reason := range []string{"storage_full", "too_large", "write_failed"} {
		cases = append(cases, struct {
			ref  string
			data map[string]any
		}{guidance.UtilityWorkerReportNotKeptRef, map[string]any{"reason": reason, "chars": 48_000, "max_chars": 20_000, "bytes": 67_108_900, "max_bytes": 67_108_864}})
	}
	for _, answer := range openSearchAnswers() {
		cases = append(cases, struct {
			ref  string
			data map[string]any
		}{"recall/search-answer", answer.OpenFacts()})
	}
	for _, data := range workerRepositoryStates() {
		cases = append(cases, struct {
			ref  string
			data map[string]any
		}{"enrich/worker-repositories", data})
	}
	for i, tc := range cases {
		out, err := gr.RenderWithReach(ctx, auth.Reach, tc.ref, tc.data)
		if err != nil {
			return err
		}
		sum.InjectAndGuidanceCount++
		if strings.TrimSpace(out) != "" {
			viols := checkClaimsOnce(s, fmt.Sprintf("guidance/%s[%d] (%s)", tc.ref, i, stateLabel), out, auth, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
			sum.Violations = append(sum.Violations, viols...)
		}
	}
	return nil
}

// openSearchAnswers are the answers a recall search can give: every resolution
// with rows cut off and with records removed, except where one rules out the other.
func openSearchAnswers() []recall.Result {
	hits := []recall.Hit{{Handle: "read#1"}}
	out := []recall.Result{{Resolution: recall.ResolutionExecutorDegraded}}
	for _, unknown := range [][]recall.UnknownWorker{
		{{Field: "worker", Name: "scout"}}, {{Field: "leg", Name: "3"}}, {{Field: "leg", Name: "3"}, {Field: "worker", Name: "audit"}},
	} {
		for _, workers := range [][]string{nil, {"survey"}, {"survey", "fix"}} {
			for _, truncated := range []bool{false, true} {
				out = append(out, recall.Result{Resolution: recall.ResolutionUnknownWorker, UnknownWorkers: unknown, Workers: workers, Truncated: truncated})
			}
		}
		out = append(out, recall.Result{Resolution: recall.ResolutionUnknownWorker, UnknownWorkers: unknown, Workers: []string{"survey"}, WorkersOmitted: 3})
	}
	for _, truncated := range []bool{false, true} {
		out = append(out,
			recall.Result{Resolution: recall.ResolutionRecordDeleted, Truncated: truncated, Removed: 1},
			recall.Result{Resolution: recall.ResolutionScopeEmpty, Truncated: truncated},
			recall.Result{Resolution: recall.ResolutionNoMatchInScope, Truncated: truncated})
		for _, removed := range []int{0, 2} {
			out = append(out,
				recall.Result{Resolution: recall.ResolutionMatched, Hits: hits, Truncated: truncated, Removed: removed},
				recall.Result{Resolution: recall.ResolutionExecutorDegraded, Hits: hits, Truncated: truncated, Removed: removed})
		}
	}
	return out
}

// closedEditorPromptVars mirrors editorPromptVars in
// internal/api/extensionadmin/contributions_invoke.go.
func closedEditorPromptVars() map[string]any {
	return map[string]any{
		"path":         "/workspace/internal/foo/bar.go",
		"path_display": "internal/foo/bar.go",
		"root_id":      "root-0",
		"start_line":   10,
		"end_line":     25,
		"symbol":       "LoadConfig",
		"finding_id":   "finding-1",
		"instruction":  "ReadConfig",
	}
}

func stockWorkerOverlay(reps []workerRep) (hoststate.PackOverlay, error) {
	for i := range reps {
		if reps[i].ws.Overlay.ID == "stock" {
			return reps[i].ws.Overlay, nil
		}
	}
	return hoststate.PackOverlay{}, fmt.Errorf("missing stock worker overlay for editor turns")
}

// editorTurnReader prefixes the name of a reader that is an editor turn.
const editorTurnReader = "editor-turn:"

// stockEditorRep is the reader of an editor turn that runs on profileID, which
// offers all its tools from the first request.
func stockEditorRep(ctx context.Context, overlay hoststate.PackOverlay, profileID string) (workerRep, error) {
	ws, err := hoststate.BuildWorkerState(ctx, overlay, hoststate.WorkerAgent{
		ID:          profileID,
		ToolProfile: profileID,
	}, hoststate.WorkerSeed{
		Posture:           api.SessionPostureBuild,
		BranchView:        hoststate.BranchMainGit,
		RootCount:         1,
		Loading:           hoststate.WorkerLoadingStickyOnly,
		ParentSessionMode: api.SessionModeAgent,
		WebSearch:         true,
	})
	if err != nil {
		return workerRep{}, err
	}
	if ws.Excluded {
		return workerRep{}, fmt.Errorf("stock editor preset %s excluded: %s", profileID, ws.ExcludedReason)
	}
	ws.ID, ws.EditorTurn = editorTurnReader+profileID, true
	auth, err := hoststate.FreezeWorkerAuthority(ctx, ws)
	if err != nil {
		return workerRep{}, err
	}
	return workerRep{ws: ws, auth: auth}, nil
}

func renderEditorActionPrompts(
	ctx context.Context,
	s *Stock,
	gr *prompts.GuidanceRenderer,
	wReps []workerRep,
	sum *CartesianSummary,
) error {
	view, err := catalogview.Build(ctx, configlayout.FindModuleRoot(), s.Catalog)
	if err != nil {
		return err
	}
	return renderEditorActionsForReps(ctx, s, gr, view.Contributions.EditorActions(), wReps, sum)
}

func renderEditorActionsForReps(
	ctx context.Context,
	s *Stock,
	gr *prompts.GuidanceRenderer,
	actions []*contribution.EditorAction,
	wReps []workerRep,
	sum *CartesianSummary,
) error {
	stockOverlay, err := stockWorkerOverlay(wReps)
	if err != nil {
		return err
	}
	occ := closedEditorPromptVars()
	covered := map[bool]bool{}
	for _, action := range actions {
		preset, ok := editorturn.PresetBoundaryFor(action.Execution.Preset)
		if !ok {
			return fmt.Errorf("missing editor preset %s", action.Execution.Preset)
		}
		ref := strings.TrimPrefix(action.Execution.PromptRef, "guidance/")
		rep, err := stockEditorRep(ctx, stockOverlay, preset.ToolProfile)
		if err != nil {
			return fmt.Errorf("editor action %s stock preset %s: %w", ref, preset.ToolProfile, err)
		}
		if writes := rep.auth.Reader.Held()["command_mutation"]; writes != preset.Writes {
			return fmt.Errorf("editor action %s stock preset %s command_mutation=%t, want %t", ref, preset.ToolProfile, writes, preset.Writes)
		}
		text, err := gr.RenderWithReader(ctx, rep.auth.Reader, ref, occ)
		if err != nil {
			return err
		}
		covered[preset.Writes] = true
		sum.InjectAndGuidanceCount++
		viols := checkClaimsOnce(s, ref+" ("+rep.ws.ID+")", text, rep.auth, rep.ws.ParentSessionMode, rep.ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
		sum.Violations = append(sum.Violations, viols...)
	}
	if !covered[true] || !covered[false] {
		return fmt.Errorf("stock editor actions must exercise inspect and edit presets")
	}
	return nil
}

func renderStructuralGuidanceVariants(
	ctx context.Context,
	s *Stock,
	gr *prompts.GuidanceRenderer,
	zeroAuth hoststate.TurnAuthority,
	sum *CartesianSummary,
) error {
	var recordGaps []map[string]any
	for _, reason := range recordrelations.IncompleteReasons() {
		recordGaps = append(recordGaps, map[string]any{"relation": "git_commits", "reason": string(reason)})
	}
	cases := []struct {
		ref  string
		data map[string]any
	}{
		{"enrich/overlay-parent-rejected", map[string]any{"overlay_id": "ov-1", "parent_id": "ov-0"}},
		{"enrich/sqlite3-incomplete", map[string]any{"incomplete_evidence": true, "truncated_output": false, "unresolved_calls": int64(0)}},
		{"enrich/sqlite3-incomplete", map[string]any{"incomplete_evidence": true, "truncated_output": true, "unresolved_calls": int64(3)}},
		{"enrich/sqlite3-incomplete", map[string]any{"incomplete_evidence": false, "truncated_output": true, "unresolved_calls": int64(0)}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "both_changed"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "edits_overlap"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "attributes_overlap"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "linked_files_differ"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "worker_deleted"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "project_deleted"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "both_added"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "no_base"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "several_bases"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "base_unreadable"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "base_too_large", "side": ""}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "base_too_large", "side": "project"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "base_too_large", "side": "worker"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "base_damaged"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "unsupported_kind"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "replaced_folder_gone"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "worker_folder_only"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "project_folder_only"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "folder_permissions"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "not_regular"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "project_not_file"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "link_place_changed"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "not_permitted"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "folder_holds_more"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "same_place", "other": "internal/auth/login.go"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "same_place_kept", "other": "internal/auth/login.go"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "takes_folder", "other": "internal/auth/login.go"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "in_taken_folder", "other": "internal/auth/login.go"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "takes_kept_folder", "other": "internal/auth/login.go"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "in_absent_folder", "other": "internal/auth/login.go"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "in_no_folder", "other": "internal/auth/login.go"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_unreadable", "side": "base"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_unreadable", "side": "project"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_unreadable", "side": "worker"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_unreadable", "side": ""}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_too_large", "side": "base", "limit_mib": 2}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_too_large", "side": "project", "limit_mib": 2}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_too_large", "side": "worker", "limit_mib": 2}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_not_text", "side": "base"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_not_text", "side": "project"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_not_text", "side": "worker"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_encoding", "side": "base", "encoding": "utf-16le"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_encoding", "side": "project", "encoding": "utf-16le"}},
		{"enrich/overlay-conflict-cause", map[string]any{"cause": "side_encoding", "side": "worker", "encoding": "utf-16le"}},
		{"enrich/overlay-ready-advisory", map[string]any{"choice": "clean"}},
		{"enrich/overlay-ready-advisory", map[string]any{"choice": "opaque"}},
		{"enrich/overlay-ready-advisory", map[string]any{"choice": "entry"}},
		{"enrich/overlay-ready-advisory", map[string]any{"choice": "shared_target"}},
		{"enrich/overlay-ready-advisory", map[string]any{"choice": "reconciled"}},
		{"enrich/overlay-ready-advisory", map[string]any{"choice": "overlapping"}},
		{"enrich/overlay-ready-advisory", map[string]any{"choice": "attributes"}},
		{"enrich/overlay-ready-advisory", map[string]any{"choice": "linked"}},
		{"enrich/sqlite3-incomplete", map[string]any{"incomplete_evidence": true, "truncated_output": false, "unresolved_calls": int64(0), "coverage_table": "coverage", "gaps": recordGaps}},
		{"enrich/sqlite3-incomplete", map[string]any{"incomplete_evidence": true, "truncated_output": false, "unresolved_calls": int64(0), "coverage_table": "", "gaps": recordGaps[:1]}},
		{"reject/_reject", map[string]any{"effect": string(oarcore.EffectWarn), "code": "W1", "what": "Warn", "cause": "Cause", "why": "Why", "fix": "Adjust.", "instead": "Stop.", "execution": map[string]any{"not_started": true}}},
		{"reject/_reject", map[string]any{"effect": string(oarcore.EffectBlock), "code": "B1", "what": "Same", "cause": "Same", "why": "Same", "fix": "", "instead": "", "execution": map[string]any{"active": true}}},
		{"reject/_reject", map[string]any{"effect": string(oarcore.EffectBlock), "code": "B2", "what": "What", "execution": map[string]any{"observed": true}}},
		{"reject/_reject", map[string]any{"effect": string(oarcore.EffectBlock), "code": "B3", "what": "What"}},
		{"reject/spec-posture-block", map[string]any{"phase_required": true, "phase_name": "implement", "what": "W", "cause": "C", "why": "Y", "fix": "F", "instead": "I", "required": "R", "details": "D"}},
		{"reject/spec-posture-block", map[string]any{}},
		{"utility/catalog-discovery", map[string]any{"total": 0, "has_more": false}},
		{"utility/catalog-discovery", map[string]any{"total": 5, "has_more": true}},
		{"utility/catalog-discovery", map[string]any{"total": 3, "has_more": false}},
		{"utility/command-result-missing", map[string]any{"completed": false}},
		{"utility/command-result-missing", map[string]any{"completed": true}},
		{"utility/reserved-paths-unread", nil},
		{"utility/source-remove-permanent", map[string]any{"files": 1, "recovery_known": false, "recovery_bytes": 0, "content_bytes": 100}},
		{"utility/source-remove-permanent", map[string]any{"files": 2, "recovery_known": true, "recovery_bytes": 50, "content_bytes": 100}},
		{"utility/source-remove-permanent", map[string]any{"files": 2, "recovery_known": true, "recovery_bytes": 100, "content_bytes": 100}},
	}
	for _, data := range missingResultStates() {
		cases = append(cases, struct {
			ref  string
			data map[string]any
		}{"utility/call-result-missing", data})
	}
	for _, data := range callRecordStates() {
		cases = append(cases, struct {
			ref  string
			data map[string]any
		}{"utility/call-record", data})
	}
	for _, user := range []bool{false, true} {
		cases = append(cases, struct {
			ref  string
			data map[string]any
		}{"utility/worker-decision-answer", map[string]any{"question": "Which file?", "answer": "main.go", "user": user}})
	}
	for _, receipt := range progressReceiptStates() {
		cases = append(cases, struct {
			ref  string
			data map[string]any
		}{"enrich/progress-receipt", receipt.MessageFacts()})
	}

	for i, tc := range cases {
		out, err := gr.Render(ctx, tc.ref, tc.data)
		if err != nil {
			return err
		}
		sum.InjectAndGuidanceCount++
		if strings.TrimSpace(out) != "" {
			viols := checkClaimsOnce(s, fmt.Sprintf("structural-guidance/%s[%d]", tc.ref, i), out, zeroAuth, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
			sum.Violations = append(sum.Violations, viols...)
		}
	}
	return nil
}

// missingResultStates are the completed calls of the coordinator and of a worker
// whose result was not stored: one that only read, a worker's report, one that
// started a worker, and ones that changed no, some and many files.
func missingResultStates() []map[string]any {
	state := func(readOnly, report bool, worker string, changed []string, more int) map[string]any {
		return map[string]any{"read_only": readOnly, "report_lost": report, "worker": worker, "changed": changed, "changed_more": more}
	}
	return []map[string]any{
		state(true, false, "", nil, 0),
		state(false, true, "", nil, 0),
		state(false, false, "path-explorer-1", nil, 0),
		state(false, false, "", nil, 0),
		state(false, false, "", []string{"main.go"}, 0),
		state(false, false, "", []string{"main.go", "data.db"}, 7),
	}
}

// callRecordStates are the calls whose output was refused: each thing a call can
// have done on its own, and all of them together, for a call that ended and for
// one that was cut off.
func callRecordStates() []map[string]any {
	facts := []map[string]any{
		{"changed": []string{"main.go"}},
		{"changed": []string{"main.go", "data.db"}, "changed_more": 7},
		{"changed_unnamed": true},
		{"records": []string{"plan"}},
		{"records": []string{"plan", "findings"}},
		{"notices": []string{"plan 3: another change came first."}},
		{"exited": true, "exit_status": 0},
		{"exited": true, "exit_status": 2},
		{"running": "shell-1"},
		{"ended": "shell-1"},
		{"jobs": []string{"job-1"}},
		{"jobs": []string{"job-1", "job-2"}},
		{"worker": "path-explorer-1"},
		{"instruction": "queued"},
		{"step_done": true},
		{"verdict": "approve"},
		{"report_accepted": true},
		{"operation": "overlay_promotion", "state": "promoted"},
	}
	all := map[string]any{}
	for _, fact := range facts {
		maps.Copy(all, fact)
	}
	delete(all, "changed_unnamed")
	delete(all, "ended")
	var states []map[string]any
	for _, fact := range append(facts, all) {
		for _, interrupted := range []bool{false, true} {
			state := maps.Clone(fact)
			state["interrupted"] = interrupted
			states = append(states, state)
		}
	}
	return states
}

func renderZeroToolUtilityPrompts(
	ctx context.Context,
	s *Stock,
	ur *prompts.UtilityPromptRenderer,
	zeroAuth hoststate.TurnAuthority,
	sum *CartesianSummary,
) error {
	dataA := map[string]any{
		"query": "auth", "task_hint": "login flow", "max_seeds": 3, "max_hosts": 4,
		"min_leads": 2, "max_leads": 5, "expand_min": 2, "expand_max": 4,
		"hit_target": 5, "period_current": true, "period": "current",
		"weekday": "Saturday", "date": "2026-08-15", "cutoff": "2025-01",
		"goal": "ship", "tool": "command",
		"steps": "1. ls", "receipts": "1 ok", "output": "", "call_result": "",
		"command": "ls", "movement": "checkout feat", "diffs": "",
		"user_intent": "ship", "worker_brief": "fix", "tracked_plan": "- [x] 1",
		"recent_results": "ok", "action": "verify",
		"phase_scope": "", "host_facts": "", "assistant_reasoning": "", "assistant_note": "",
		"result_handle": "res-1", "worker": "impl-1", "round": 1, "assignment": "fix",
		"outcome": "complete", "report": "done", "reasoning": "verified",
		"current_request": "continue", "prior_continuation": "{}",
		"recent_messages": []map[string]any{
			{
				"message_id": "msg-tool-1", "ordinal": 2, "part": 1, "more": true,
				"role": "tool", "origin": "tool_result", "authority": "none", "trust_tier": "observed",
				"compaction_strategy": "summary", "host_secret_redaction": true, "host_secret_references": true,
				"result_tool": "command", "result_call_id": "call-1", "evidence_handles": "read#1, read#2",
				"payload": "first slice of command output",
			},
			{
				"message_id": "msg-asst-2", "ordinal": 3, "part": 1, "more": false,
				"role": "assistant", "origin": "model", "authority": "none", "trust_tier": "untrusted",
				"payload": "ok",
			},
		},
		"focus": "entry", "budget": 3,
		"candidates": []map[string]any{
			{"handle": "read#1", "path": "a.go", "lines": "1-10", "preview": "package a"},
			{"handle": "read#2", "path": "b.go", "lines": "", "preview": "package b"},
		},
	}
	dataB := map[string]any{
		"query": "q", "task_hint": "", "max_seeds": 2, "max_hosts": 2,
		"min_leads": 1, "max_leads": 2, "expand_min": 1, "expand_max": 2,
		"hit_target": 2, "period_current": false, "period": "2024",
		"weekday": "Sunday", "date": "2026-08-16", "cutoff": "",
		"goal": "ship", "tool": "command",
		"steps": "", "receipts": "", "output": "main.go", "call_result": "done",
		"command": "", "movement": "", "diffs": "+1 -0",
		"user_intent": "", "worker_brief": "", "tracked_plan": "", "recent_results": "", "action": "",
		"phase_scope": "execute", "host_facts": "clean", "assistant_reasoning": "sound", "assistant_note": "ready",
		"result_handle": "res-2", "worker": "", "round": 0, "assignment": "",
		"outcome": "", "report": "", "reasoning": "stopped early",
		"current_request": "", "prior_continuation": "{}",
		"focus": "none", "budget": 1,
	}
	for _, ref := range prompts.ZeroToolUtilityTemplates() {
		variants := []map[string]any{dataA, dataB}
		if ref == "utility/worker-result-user" {
			variants = append(variants, map[string]any{"result_handle": "res-3", "reasoning": ""})
		}
		for dIdx, d := range variants {
			out, err := ur.Render(ctx, ref, d)
			if err != nil {
				return err
			}
			sum.InjectAndGuidanceCount++
			viols := checkClaimsOnce(s, fmt.Sprintf("zero-tool-utility/%s[%d]", ref, dIdx), out, zeroAuth, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
			sum.Violations = append(sum.Violations, viols...)
		}
	}
	return nil
}

func runGateFeedbackRenders(
	ctx context.Context,
	s *Stock,
	sum *CartesianSummary,
) error {
	gateCat, err := feedback.LoadGateFeedbackCatalogWithCatalog(s.Catalog)
	if err != nil {
		return err
	}
	// Discover every authored gate-feedback leaf directly from the catalog so
	// newly added leaves cannot escape Cartesian verification.
	leaves := gateCat.GateIDs()
	if len(leaves) == 0 {
		return fmt.Errorf("gate-feedback catalog discovered no leaves")
	}
	for _, leaf := range leaves {
		for _, withSignals := range []bool{true, false} {
			fCtx := map[string]any{}
			if withSignals {
				fCtx = feedback.PlanStubGateExtras("")
				fCtx["advance_when_gate_met"] = "coordinator"
				fCtx["review_agents"] = []string{"skeptic"}
			}
			out, rErr := gateCat.RenderGateFeedback(ctx, leaf, fCtx)
			if rErr != nil {
				return rErr
			}
			if strings.TrimSpace(out) == "" {
				return fmt.Errorf("gate-feedback leaf %q (withSignals=%t) rendered empty", leaf, withSignals)
			}
			sum.InjectAndGuidanceCount++
		}
	}
	return nil
}

// utilitySessionBaseAuthority picks a coordinator rep whose session can mint
// read# handles so zero-tool utility prompts (compaction, curator) evaluate
// historical transcript handles against a session that can produce them.
func utilitySessionBaseAuthority(cReps []coordRep) hoststate.TurnAuthority {
	for _, cr := range cReps {
		if cr.auth.Reader.Mints()["read"] {
			return cr.auth
		}
	}
	return cReps[0].auth
}

func zeroToolAuthority(base hoststate.TurnAuthority) hoststate.TurnAuthority {
	out := base
	out.Metas = nil
	out.Offered = nil
	out.Schemas = map[string]map[string]any{}
	out.PostLoadSchemas = nil
	out.ProgramReach = nil
	out.ProgramTable = nil
	out.Reach = toolreach.Offered(nil)
	return out
}

// progressReceiptStates crosses what a progress update can change with what it
// can leave open.
func progressReceiptStates() []progress.UpdateReceipt {
	row := func(id, state string) progress.Row { return progress.Row{ID: id, State: state, Label: "Deliver " + id} }
	rows := func(before ...progress.Row) []progress.Row { return before }
	worker := func(n int) *progress.Reconciliation {
		var left []progress.UnaccountedResult
		for i := range n {
			left = append(left, progress.UnaccountedResult{Handle: fmt.Sprintf("result-%d", i)})
		}
		return &progress.Reconciliation{Unaccounted: left}
	}
	var out []progress.UpdateReceipt
	for _, open := range [][]progress.Row{nil, rows(row("p3", progress.ProgressStatePending)), rows(row("p3", progress.ProgressStatePending), row("p4", progress.ProgressStatePending))} {
		for _, unaccounted := range []int{0, 1, 2} {
			for _, acknowledged := range [][]string{nil, {"result-a"}, {"result-a", "result-b"}} {
				for _, change := range []struct {
					changed []progress.Row
					removed []string
				}{{}, {changed: rows(row("p1", progress.ProgressStateDone))}, {removed: []string{"p2"}}, {changed: rows(row("p1", progress.ProgressStateDone)), removed: []string{"p2"}}} {
					out = append(out, progress.NewUpdateReceipt(progress.MutationResult{
						Updated: len(change.changed)+len(change.removed) > 0, ChangedRows: change.changed, RemovedItemIDs: change.removed,
						AcknowledgedResults: acknowledged,
						Snapshot:            progress.Snapshot{Rows: open, Reconciliation: worker(unaccounted)},
					}, nil))
				}
			}
		}
	}
	return out
}
