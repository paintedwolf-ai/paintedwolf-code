package promptcache

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// independentWorkloadSpec is the single authoritative PC11 workload schedule
// specification shared by the 48-cell capture validator, independent reference
// ceiling planner, checkpoint labels, turn-state lifecycle, and causal ordering
// checks.
type independentWorkloadSpec struct {
	coordCalls                 int
	workerCalls                int
	minUtilityCalls            int
	filesRead                  int
	requireWrite               bool
	workerJobsCompleted        int
	minWorkerOverlap           int
	requireWorkerCheck         bool
	restartBoots               int
	restartAtCall              int
	requireRecall              bool
	coordCheckpoints           []int
	workerCompleteCheckpoint   int
	progressSeeded             bool
	progressUpdateStep         int
	writeImplArrivalStep       int
	progressArrivalStep        int
	recallIndexArrivalStep     int
	recallRecordArrivalStep    int
	fanoutAckStep              int
	fanoutSynthesisStep        int
	workflowBoundaryChromeRows int
	firstPrompt                string
	boot2CheckpointReply       string
	boot2Prompt                string
	recallAnchorQuery          string
	recallWirePrefix           string
	recallRecordSourceSeq      int64
}

func independentReplayWorkloadSpec(workload string) (independentWorkloadSpec, bool) {
	switch workload {
	case "review_short":
		return independentWorkloadSpec{
			coordCalls:              40,
			minUtilityCalls:         1,
			filesRead:               37,
			requireRecall:           true,
			coordCheckpoints:        []int{1, 20, 40},
			recallIndexArrivalStep:  39,
			recallRecordArrivalStep: 40,
			firstPrompt:             "Inspect pkg/mod001.go through pkg/mod037.go and recover H48Anchor001 via recall.",
			recallAnchorQuery:       "H48Anchor001",
			recallWirePrefix:        "call_h48",
			recallRecordSourceSeq:   6,
		}, true
	case "implementation_long":
		return independentWorkloadSpec{
			coordCalls:                 300,
			minUtilityCalls:            1,
			filesRead:                  296,
			requireWrite:               true,
			requireRecall:              true,
			coordCheckpoints:           []int{1, 100, 200, 300},
			progressSeeded:             true,
			progressUpdateStep:         297,
			writeImplArrivalStep:       297,
			progressArrivalStep:        298,
			recallIndexArrivalStep:     299,
			recallRecordArrivalStep:    300,
			workflowBoundaryChromeRows: 2,
			firstPrompt:                "Inspect pkg/mod001.go through pkg/mod297.go and recover H48Anchor001 via recall.",
			recallAnchorQuery:          "H48Anchor001",
			recallWirePrefix:           "call_h48",
			recallRecordSourceSeq:      8,
		}, true
	case "restart_mid_session":
		return independentWorkloadSpec{
			coordCalls:              300,
			minUtilityCalls:         1,
			filesRead:               296,
			restartBoots:            2,
			restartAtCall:           150,
			requireRecall:           true,
			coordCheckpoints:        []int{1, 150, 300},
			recallIndexArrivalStep:  299,
			recallRecordArrivalStep: 300,
			firstPrompt:             "Inspect pkg/mod001.go through pkg/mod149.go and checkpoint at call 150.",
			boot2CheckpointReply:    "H48 boot1 checkpoint at call 150 persisted.",
			boot2Prompt:             "Continue after restart at call 150, inspect pkg/mod151.go through pkg/mod297.go, and recover H48RestartAnchor001.",
			recallAnchorQuery:       "H48RestartAnchor001",
			recallWirePrefix:        "call_rb",
			recallRecordSourceSeq:   6,
		}, true
	case "worker_fanout":
		return independentWorkloadSpec{
			coordCalls:               5,
			workerCalls:              6,
			minUtilityCalls:          1,
			filesRead:                3,
			workerJobsCompleted:      3,
			minWorkerOverlap:         2,
			requireWorkerCheck:       true,
			coordCheckpoints:         []int{1, 5},
			workerCompleteCheckpoint: 6,
			progressSeeded:           true,
			progressUpdateStep:       4,
			fanoutAckStep:            4,
			fanoutSynthesisStep:      5,
			firstPrompt:              "Fan out 3 parallel researcher workers to inspect worker_a.go, worker_b.go, and worker_c.go.",
		}, true
	default:
		return independentWorkloadSpec{}, false
	}
}

// pc11ScriptedStepEvent identifies the single logical workload event arriving
// at a scripted coordinator step. All turn-token, binding, tool-call, OAI
// framing, byte-estimate, and row-count accounting functions classify each step
// through pc11ClassifyScriptedCoordinatorStep rather than repeating workload
// step schedules.
type pc11ScriptedStepEvent int

const (
	pc11EventUnknown pc11ScriptedStepEvent = iota
	pc11EventFirstPrompt
	pc11EventFirstModRead
	pc11EventModRead
	pc11EventWriteImpl
	pc11EventUpdateProgress
	pc11EventRecallIndex
	pc11EventRecallRecord
	pc11EventRestartBoot2
	pc11EventFanoutRequestTools
	pc11EventFanoutDispatch3
	pc11EventFanoutWaitWake
	pc11EventFanoutUpdateProgress
)

func pc11ClassifyScriptedCoordinatorStep(workload string, step, totalCoord int) pc11ScriptedStepEvent {
	if step <= 1 {
		return pc11EventFirstPrompt
	}
	spec, ok := independentReplayWorkloadSpec(workload)
	if !ok {
		return pc11EventUnknown
	}
	if spec.fanoutAckStep > 0 {
		switch step {
		case 2:
			return pc11EventFanoutRequestTools
		case 3:
			return pc11EventFanoutDispatch3
		case spec.fanoutAckStep:
			return pc11EventFanoutWaitWake
		default:
			return pc11EventFanoutUpdateProgress
		}
	}
	// Resolve tail arrival steps relative to totalCoord when callers evaluate a
	// custom-length synthetic plan, defaulting to spec's canonical schedule when
	// totalCoord matches spec.coordCalls.
	tailShift := totalCoord - spec.coordCalls
	switch {
	case step == 2:
		return pc11EventFirstModRead
	case spec.restartAtCall > 0 && step == spec.restartAtCall+1:
		return pc11EventRestartBoot2
	case spec.writeImplArrivalStep > 0 && step == spec.writeImplArrivalStep+tailShift:
		return pc11EventWriteImpl
	case spec.progressArrivalStep > 0 && step == spec.progressArrivalStep+tailShift:
		return pc11EventUpdateProgress
	case spec.recallIndexArrivalStep > 0 && step == spec.recallIndexArrivalStep+tailShift:
		return pc11EventRecallIndex
	case spec.recallRecordArrivalStep > 0 && step == spec.recallRecordArrivalStep+tailShift:
		return pc11EventRecallRecord
	default:
		return pc11EventModRead
	}
}

func pc11CheckpointLabel(workload, producer string, coordStep, workerStep int) string {
	spec, ok := independentReplayWorkloadSpec(workload)
	if !ok {
		return ""
	}
	if producer == string(modelcall.ProducerCoordinator) && slices.Contains(spec.coordCheckpoints, coordStep) {
		return fmt.Sprintf("coord_%d", coordStep)
	}
	if producer == string(modelcall.ProducerWorker) && spec.workerCompleteCheckpoint > 0 && workerStep == spec.workerCompleteCheckpoint {
		return "workers_complete"
	}
	return ""
}

func host48FirstPrompt(workload string) string {
	spec, ok := independentReplayWorkloadSpec(workload)
	if !ok || spec.firstPrompt == "" {
		panic(fmt.Sprintf("host48FirstPrompt: unknown PC11 workload %q", workload))
	}
	return spec.firstPrompt
}

func host48RestartBoot2CheckpointAndPrompt() (checkpointReply, boot2Prompt string) {
	spec, _ := independentReplayWorkloadSpec("restart_mid_session")
	return spec.boot2CheckpointReply, spec.boot2Prompt
}

// pc11StepTurnStateTokens derives each coordinator step's turn-state token
// contribution strictly from the authoritative independentWorkloadSpec
// progress lifecycle:
//   - implementation_long (progressSeeded, progressUpdateStep=297): pending on
//     steps 1..297, suppressed (0) on step 298 (turn immediately after the
//     update_progress response), and done on steps 299..300.
//   - worker_fanout (progressSeeded, fanoutAckStep=4, fanoutSynthesisStep=5):
//     pending on steps 1..3, fanoutAck (pending + 3 unaccounted worker results
//     + delivered roster) on wake step 4 before update_progress executes, and
//     fanoutSynth (idle worker roster; progress suppressed after update_progress)
//     on synthesis step 5.
func pc11StepTurnStateTokens(workload string, step, _ int, src, providerSrc pc11ExecutableSourceCounts) (wireTok, fitTok, provTok int) {
	spec, ok := independentReplayWorkloadSpec(workload)
	if !ok || !spec.progressSeeded {
		return 0, 0, 0
	}
	if spec.fanoutAckStep > 0 {
		switch {
		case step < spec.fanoutAckStep:
			return src.turnStatePending, src.fitTurnStatePending, providerSrc.turnStatePending
		case step == spec.fanoutAckStep:
			return src.turnStateFanoutAck, src.fitTurnStateFanoutAck, providerSrc.turnStateFanoutAck
		default:
			return src.turnStateFanoutSynth, src.fitTurnStateFanoutSynth, providerSrc.turnStateFanoutSynth
		}
	}
	switch {
	case step <= spec.progressUpdateStep:
		return src.turnStatePending, src.fitTurnStatePending, providerSrc.turnStatePending
	case step == spec.progressUpdateStep+1:
		return 0, 0, 0
	default:
		return src.turnStateDone, src.fitTurnStateDone, providerSrc.turnStateDone
	}
}

func lookupAllowanceManifest(
	manifests []AllowanceManifest,
	workload, windowMode string,
) (AllowanceManifest, error) {
	for _, m := range manifests {
		if m.WorkloadID == workload && m.WindowCellID == windowMode {
			return m, nil
		}
	}
	return AllowanceManifest{}, fmt.Errorf("allowance manifest missing for %s/%s", workload, windowMode)
}

func findProducerAllowance(
	inv []ProducerOccurrenceAllowance,
	kind modelcall.SessionProducerKind,
) (ProducerOccurrenceAllowance, bool) {
	for _, item := range inv {
		if item.Kind == kind {
			return item, true
		}
	}
	return ProducerOccurrenceAllowance{}, false
}

func pc11ScriptedCoordinatorTurnTokens(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) (histCap, histMin int) {
	switch pc11ClassifyScriptedCoordinatorStep(workload, step, totalCoord) {
	case pc11EventFirstPrompt:
		return occ.firstUserPrompt, occ.firstUserPrompt
	case pc11EventFanoutRequestTools:
		return occ.requestToolsTask, occ.requestToolsTask
	case pc11EventFanoutDispatch3:
		return occ.fanoutDispatch3, occ.fanoutDispatch3
	case pc11EventFanoutWaitWake:
		return occ.fanoutWaitWake, occ.fanoutWaitWake
	case pc11EventFanoutUpdateProgress:
		if occ.fanoutUpdateProgress > 0 {
			return occ.fanoutUpdateProgress, occ.fanoutUpdateProgress
		}
		return occ.updateProgress, occ.updateProgress
	case pc11EventFirstModRead:
		return occ.catModFirstCap, occ.catModFirstMin
	case pc11EventWriteImpl:
		return occ.writeImplTurn, occ.writeImplTurn
	case pc11EventUpdateProgress:
		return occ.updateProgress, occ.updateProgress
	case pc11EventRestartBoot2:
		return occ.restartBoot2Turn, occ.restartBoot2Turn
	case pc11EventRecallIndex:
		return occ.recallIndexTurn, occ.recallIndexTurn
	case pc11EventRecallRecord:
		return occ.recallRecordTurn, occ.recallRecordTurn
	default:
		return pc11SelectModReadCap(workload, step, occ), occ.catModTurnMin
	}
}

// pc11ScriptedCoordinatorTurnBindingTokens returns the canonical
// compaction.EstimateMessagesTokens size for coordinator step `step` (unprojected
// stored api.Message rows, excluding pre-history AGENTS.md which lives in
// projection.frame on both routes).
func pc11ScriptedCoordinatorTurnBindingTokens(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	switch pc11ClassifyScriptedCoordinatorStep(workload, step, totalCoord) {
	case pc11EventFirstPrompt:
		return occ.firstUserPromptBinding
	case pc11EventFirstModRead:
		return occ.catModFirstBinding
	case pc11EventWriteImpl:
		return occ.writeImplBinding
	case pc11EventModRead:
		return pc11SelectModReadBinding(workload, step, occ)
	default:
		capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
		return capTok
	}
}

// pc11ScriptedCoordinatorTurnFitBindingTokens returns the publisher-projected
// compaction.EstimateMessagesTokens size for coordinator step `step` (excluding
// pre-history AGENTS.md).
func pc11ScriptedCoordinatorTurnFitBindingTokens(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	switch pc11ClassifyScriptedCoordinatorStep(workload, step, totalCoord) {
	case pc11EventFirstPrompt:
		return occ.firstUserPromptBinding
	case pc11EventFirstModRead:
		return occ.catModFirstFitBinding
	case pc11EventWriteImpl:
		return occ.writeImplFitBinding
	case pc11EventModRead:
		return pc11SelectModReadFitBinding(workload, step, occ)
	default:
		capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
		return capTok
	}
}

// pc11ScriptedCoordinatorTurnOAIToolExtra returns the exact per-tool OpenAI
// wire tool_call JSON framing delta for the tool call(s) arriving at
// coordinator step `step`: 0 for opener and restart Boot 2, per-tool measured
// deltas for request_tools, 3x parallel task dispatch, update_progress, write
// command, recall index/record, and command reads.
func pc11ScriptedCoordinatorTurnOAIToolExtra(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	switch pc11ClassifyScriptedCoordinatorStep(workload, step, totalCoord) {
	case pc11EventFirstPrompt, pc11EventRestartBoot2:
		return 0
	case pc11EventFanoutRequestTools:
		if occ.openaiRequestToolsDelta > 0 {
			return occ.openaiRequestToolsDelta
		}
		return occ.openaiToolCallDelta
	case pc11EventFanoutDispatch3:
		if occ.openaiFanoutDispatch3Delta > 0 {
			return occ.openaiFanoutDispatch3Delta
		}
		return 3 * occ.openaiToolCallDelta
	case pc11EventFanoutWaitWake:
		if occ.openaiWaitDelta > 0 {
			return occ.openaiWaitDelta
		}
		return occ.openaiToolCallDelta
	case pc11EventFanoutUpdateProgress:
		if occ.openaiFanoutUpdProgDelta > 0 {
			return occ.openaiFanoutUpdProgDelta
		}
		if occ.openaiUpdateProgressDelta > 0 {
			return occ.openaiUpdateProgressDelta
		}
		return occ.openaiToolCallDelta
	case pc11EventWriteImpl:
		if occ.openaiWriteImplDelta > 0 {
			return occ.openaiWriteImplDelta
		}
		return occ.openaiToolCallDelta
	case pc11EventUpdateProgress:
		if occ.openaiUpdateProgressDelta > 0 {
			return occ.openaiUpdateProgressDelta
		}
		return occ.openaiToolCallDelta
	case pc11EventRecallIndex:
		if occ.openaiRecallIndexDelta > 0 {
			return occ.openaiRecallIndexDelta
		}
		return occ.openaiToolCallDelta
	case pc11EventRecallRecord:
		if occ.openaiRecallRecordDelta > 0 {
			return occ.openaiRecallRecordDelta
		}
		return occ.openaiToolCallDelta
	default:
		return occ.openaiToolCallDelta
	}
}

// pc11ScriptedWriteImplArgsJSON marshals the scripted implementation_long write
// command arguments through encoding/json.Marshal, which HTML-escapes '>' as
// '>'.
func pc11ScriptedWriteImplArgsJSON(windowMode string) (string, error) {
	writeCmd := fmt.Sprintf("printf 'package h48pkg\n// applied %s\n' > pkg/impl_applied.go", windowMode)
	raw, err := json.Marshal(map[string]any{"command": writeCmd})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func pc11ScriptedCoordinatorTurnToolCalls(workload, windowMode string, step, totalCoord, modIdx int) []api.ToolCall {
	ev := pc11ClassifyScriptedCoordinatorStep(workload, step, totalCoord)
	if ev == pc11EventFirstPrompt || ev == pc11EventRestartBoot2 {
		return nil
	}
	const (
		synthHostCallID  = "call_00000001"
		synthRecallMsgID = "00000000-0000-4000-8000-000000000001"
	)
	spec, _ := independentReplayWorkloadSpec(workload)
	wirePrefix := spec.recallWirePrefix
	if wirePrefix == "" {
		wirePrefix = "call_h48"
	}
	anchorQuery := spec.recallAnchorQuery
	if anchorQuery == "" {
		anchorQuery = "H48Anchor001"
	}
	sourceSeq := spec.recallRecordSourceSeq
	if sourceSeq <= 0 {
		sourceSeq = 6
	}
	n := step - 1
	switch ev {
	case pc11EventFanoutRequestTools:
		return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_load_task", Name: "request_tools", Args: map[string]any{"need": "task"}}}
	case pc11EventFanoutDispatch3:
		taskA := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_a.go and report WorkerAnchorA.")
		taskA["name"] = "worker-a"
		taskB := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_b.go and report WorkerAnchorB.")
		taskB["name"] = "worker-b"
		taskC := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_c.go and report WorkerAnchorC.")
		taskC["name"] = "worker-c"
		return []api.ToolCall{
			{ID: "call_00000001", WireID: "call_wf_a", Name: "task", Args: taskA},
			{ID: "call_00000002", WireID: "call_wf_b", Name: "task", Args: taskB},
			{ID: "call_00000003", WireID: "call_wf_c", Name: "task", Args: taskC},
		}
	case pc11EventFanoutWaitWake:
		return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_wait_workers", Name: "wait", Args: map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
		}}}
	case pc11EventFanoutUpdateProgress:
		return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_progress_done", Name: "update_progress", Args: map[string]any{
			"update": []any{map[string]any{"id": "p1", "state": "done"}},
			"acknowledge_results": []string{
				"00000000-0000-4000-8000-000000000091",
				"00000000-0000-4000-8000-000000000092",
				"00000000-0000-4000-8000-000000000093",
			},
		}}}
	case pc11EventWriteImpl:
		return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("%s_write_%03d", wirePrefix, n), Name: "command", Args: map[string]any{
			"command": fmt.Sprintf("printf 'package h48pkg\n// applied %s\n' > pkg/impl_applied.go", windowMode),
		}}}
	case pc11EventUpdateProgress:
		return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("%s_progress_%03d", wirePrefix, n), Name: "update_progress", Args: map[string]any{
			"update": []any{map[string]any{"id": "p1", "state": "done"}},
		}}}
	case pc11EventRecallIndex:
		return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("%s_rec_idx_%03d", wirePrefix, n), Name: "recall", Args: map[string]any{
			"history": map[string]any{"through_ord": 900, "search": anchorQuery},
		}}}
	case pc11EventRecallRecord:
		return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("%s_rec_body_%03d", wirePrefix, n), Name: "recall", Args: map[string]any{
			"history": map[string]any{"through_ord": 900, "message_id": synthRecallMsgID, "source_seq": sourceSeq, "format": "record", "body_runes": 4096},
		}}}
	default:
		idx := max(1, modIdx)
		return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("%s_%03d", wirePrefix, idx), Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", idx)}}}
	}
}

func pc11ScriptedCoordinatorTurnReqEstTCDelta(workload, windowMode string, step, totalCoord, modIdx int) int {
	calls := pc11ScriptedCoordinatorTurnToolCalls(workload, windowMode, step, totalCoord, modIdx)
	if len(calls) == 0 {
		return 0
	}
	return pc11EstimateRequestToolCallsSliceDelta(calls)
}

// pc11ScriptedCoordinatorTurnBindingBytes computes estimateSingleMessageBytes
// (max(1, len(body)) + len(json.Marshal(ToolCalls))) directly from independent
// scripted fixture bodies and tool calls.
func pc11ScriptedCoordinatorTurnBindingBytes(workload, windowMode string, step, totalCoord, modIdx, readBodyBytes int, occ pc11ScriptedOccurrenceSizes) int {
	ev := pc11ClassifyScriptedCoordinatorStep(workload, step, totalCoord)
	if ev == pc11EventFirstPrompt {
		return max(1, occ.firstUserPromptBytes)
	}
	if ev == pc11EventRestartBoot2 {
		return max(1, occ.restartCkptBytes) + max(1, occ.restartBoot2PromptBytes)
	}
	calls := pc11ScriptedCoordinatorTurnToolCalls(workload, windowMode, step, totalCoord, modIdx)
	tcBytes := pc11EstimateToolCallsMarshalBytes(calls)
	bodyBytes := readBodyBytes
	if bodyBytes <= 0 {
		switch ev {
		case pc11EventFanoutRequestTools:
			bodyBytes = occ.requestToolsTaskBytes
		case pc11EventFanoutDispatch3:
			bodyBytes = occ.fanoutDispatch3Bytes
		case pc11EventFanoutWaitWake:
			bodyBytes = occ.fanoutWaitWakeBytes
		case pc11EventFanoutUpdateProgress:
			if occ.fanoutUpdateProgressBytes > 0 {
				bodyBytes = occ.fanoutUpdateProgressBytes
			} else {
				bodyBytes = occ.updateProgressBytes
			}
		case pc11EventWriteImpl:
			bodyBytes = occ.writeImplBytes
		case pc11EventUpdateProgress:
			bodyBytes = occ.updateProgressBytes
		case pc11EventRecallIndex:
			bodyBytes = occ.recallIndexBytes
		case pc11EventRecallRecord:
			bodyBytes = occ.recallRecordBytes
		}
	}
	return tcBytes + max(1, bodyBytes)
}

func pc11ScriptedStepInputRows(workload string, step int) int {
	spec, _ := independentReplayWorkloadSpec(workload)
	switch pc11ClassifyScriptedCoordinatorStep(workload, step, spec.coordCalls) {
	case pc11EventFirstPrompt:
		return 1
	case pc11EventFanoutDispatch3:
		return 4
	case pc11EventFanoutWaitWake:
		return 6 // wait call + wait result + 3 worker summaries + [host:loop-wake]
	default:
		return 2
	}
}

func validatePC11WorkloadOrdering(workload string, exchanges []PairedCapturedExchange) []PC11ReferenceCeilingViolation {
	if workload != "worker_fanout" {
		return nil
	}
	var coordCount, coord2Step, coord3Step, coord4Step, workerCount, utilityCount int
	workerTurnsBySess := make(map[string][]int)
	for i, ex := range exchanges {
		step := i + 1
		switch ex.Producer {
		case string(modelcall.ProducerCoordinator):
			coordCount++
			switch coordCount {
			case 2:
				coord2Step = step
			case 3:
				coord3Step = step
			case 4:
				coord4Step = step
			}
		case string(modelcall.ProducerWorker):
			workerCount++
			workerTurnsBySess[strings.TrimSpace(ex.SessionID)] = append(workerTurnsBySess[strings.TrimSpace(ex.SessionID)], step)
		default:
			utilityCount++
		}
	}

	var out []PC11ReferenceCeilingViolation
	if coordCount != 5 || workerCount != 6 || utilityCount < 1 {
		out = append(out, PC11ReferenceCeilingViolation{
			StepIndex: 0, Invariant: "I18", Metric: "producer_ordering",
			Observed:     fmt.Sprintf("coord=%d worker=%d utility=%d", coordCount, workerCount, utilityCount),
			Allowed:      "coord=5 worker=6 utility>=1",
			PrimaryCause: "producer_order_violated",
			Detail:       "worker_fanout requires 5 coordinator, 6 worker, and >=1 utility exchanges",
		})
	}
	if coord3Step == 0 || coord4Step == 0 || coord3Step >= coord4Step {
		out = append(out, PC11ReferenceCeilingViolation{
			StepIndex: coord4Step, Invariant: "I18", Metric: "producer_ordering",
			Observed:     fmt.Sprintf("coord3_step=%d coord4_step=%d", coord3Step, coord4Step),
			Allowed:      "coord3_step<coord4_step",
			PrimaryCause: "producer_order_violated",
			Detail:       "worker_fanout requires coord 3 wait park strictly before coord 4 post-worker wake",
		})
	}
	if len(workerTurnsBySess) != 3 {
		out = append(out, PC11ReferenceCeilingViolation{
			StepIndex: 0, Invariant: "I18", Metric: "producer_ordering",
			Observed:     fmt.Sprintf("distinct_worker_sessions=%d", len(workerTurnsBySess)),
			Allowed:      "distinct_worker_sessions=3",
			PrimaryCause: "producer_order_violated",
			Detail:       "worker_fanout requires exactly 3 distinct worker sessions",
		})
	}
	for sessID, steps := range workerTurnsBySess {
		if sessID == "" || len(steps) != 2 || steps[0] >= steps[1] {
			out = append(out, PC11ReferenceCeilingViolation{
				StepIndex: 0, Invariant: "I18", Metric: "producer_ordering",
				Observed:     fmt.Sprintf("session=%q turns=%v", sessID, steps),
				Allowed:      "non_empty_session_with_2_ordered_turns",
				PrimaryCause: "producer_order_violated",
				Detail:       fmt.Sprintf("worker session %q must complete 2 strictly ordered turns", sessID),
			})
		}
		for _, wStep := range steps {
			if coord2Step == 0 || wStep <= coord2Step {
				out = append(out, PC11ReferenceCeilingViolation{
					StepIndex: wStep, Invariant: "I18", Metric: "producer_ordering",
					Observed:     fmt.Sprintf("worker_step=%d coord2_step=%d", wStep, coord2Step),
					Allowed:      fmt.Sprintf("worker_step>%d", coord2Step),
					PrimaryCause: "producer_order_violated",
					Detail:       fmt.Sprintf("worker session %q exchange at step %d occurred before coord 2 dispatch at step %d", sessID, wStep, coord2Step),
				})
			}
			if coord4Step > 0 && wStep >= coord4Step {
				out = append(out, PC11ReferenceCeilingViolation{
					StepIndex: wStep, Invariant: "I18", Metric: "producer_ordering",
					Observed:     fmt.Sprintf("worker_step=%d coord4_step=%d", wStep, coord4Step),
					Allowed:      fmt.Sprintf("worker_step<%d", coord4Step),
					PrimaryCause: "producer_order_violated",
					Detail:       fmt.Sprintf("worker session %q exchange at step %d occurred at or after coord 4 wake at step %d", sessID, wStep, coord4Step),
				})
			}
		}
	}
	return out
}


func host48WindowModeIDs() []string {
	ids := make([]string, len(host48WindowSpecs))
	for i, w := range host48WindowSpecs {
		ids[i] = w.ID
	}
	return ids
}

// TestPC11ValidateCombined48CellInventoryFromEnv merges all shard*.json
// inventory files in PW_COMBINED_48CELL_INVENTORY_DIR and enforces that all 48
// cells are present with outcome passed_positive (requireAll48Positive=true).
// Returns cleanly when the env var is unset.
