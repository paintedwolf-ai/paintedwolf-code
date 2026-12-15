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
	fanoutAckStep              int
	fanoutSynthesisStep        int
	workflowBoundaryChromeRows int
	firstPrompt                string
	boot2CheckpointReply       string
	boot2Prompt                string
}

func independentReplayWorkloadSpec(workload string) (independentWorkloadSpec, bool) {
	switch workload {
	case "review_short":
		return independentWorkloadSpec{
			coordCalls:       40,
			minUtilityCalls:  1,
			filesRead:        37,
			requireRecall:    true,
			coordCheckpoints: []int{1, 20, 40},
			firstPrompt:      "Inspect pkg/mod001.go through pkg/mod037.go and recover H48Anchor001 via recall.",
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
			workflowBoundaryChromeRows: 2,
			firstPrompt:                "Inspect pkg/mod001.go through pkg/mod297.go and recover H48Anchor001 via recall.",
		}, true
	case "restart_mid_session":
		return independentWorkloadSpec{
			coordCalls:           300,
			minUtilityCalls:      1,
			filesRead:            296,
			restartBoots:         2,
			restartAtCall:        150,
			requireRecall:        true,
			coordCheckpoints:     []int{1, 150, 300},
			firstPrompt:          "Inspect pkg/mod001.go through pkg/mod149.go and checkpoint at call 150.",
			boot2CheckpointReply: "H48 boot1 checkpoint at call 150 persisted.",
			boot2Prompt:          "Continue after restart at call 150, inspect pkg/mod151.go through pkg/mod297.go, and recover H48RestartAnchor001.",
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
	if spec, ok := independentReplayWorkloadSpec(workload); ok && spec.firstPrompt != "" {
		return spec.firstPrompt
	}
	return "Inspect repository modules."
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
	if step == 1 {
		return occ.firstUserPrompt, occ.firstUserPrompt
	}
	switch workload {
	case "worker_fanout":
		switch step {
		case 2:
			return occ.requestToolsTask, occ.requestToolsTask
		case 3:
			return occ.fanoutDispatch3, occ.fanoutDispatch3
		case 4:
			return occ.fanoutWaitWake, occ.fanoutWaitWake
		default:
			if occ.fanoutUpdateProgress > 0 {
				return occ.fanoutUpdateProgress, occ.fanoutUpdateProgress
			}
			return occ.updateProgress, occ.updateProgress
		}
	case "implementation_long":
		switch step {
		case 2:
			return occ.catModFirstCap, occ.catModFirstMin
		case totalCoord - 3:
			return occ.writeImplTurn, occ.writeImplTurn
		case totalCoord - 2:
			return occ.updateProgress, occ.updateProgress
		case totalCoord - 1:
			return occ.recallIndexTurn, occ.recallIndexTurn
		case totalCoord:
			return occ.recallRecordTurn, occ.recallRecordTurn
		default:
			return pc11SelectModReadCap(workload, step, occ), occ.catModTurnMin
		}
	case "restart_mid_session":
		switch step {
		case 2:
			return occ.catModFirstCap, occ.catModFirstMin
		case 151:
			return occ.restartBoot2Turn, occ.restartBoot2Turn
		case totalCoord - 1:
			return occ.recallIndexTurn, occ.recallIndexTurn
		case totalCoord:
			return occ.recallRecordTurn, occ.recallRecordTurn
		default:
			return pc11SelectModReadCap(workload, step, occ), occ.catModTurnMin
		}
	default: // review_short
		switch step {
		case 2:
			return occ.catModFirstCap, occ.catModFirstMin
		case totalCoord - 1:
			return occ.recallIndexTurn, occ.recallIndexTurn
		case totalCoord:
			return occ.recallRecordTurn, occ.recallRecordTurn
		default:
			return pc11SelectModReadCap(workload, step, occ), occ.catModTurnMin
		}
	}
}

// pc11ScriptedCoordinatorTurnBindingTokens returns the canonical
// compaction.EstimateMessagesTokens size for coordinator step `step` (unprojected
// stored api.Message rows, excluding pre-history AGENTS.md which lives in
// projection.frame on both routes).
func pc11ScriptedCoordinatorTurnBindingTokens(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	if step == 1 {
		return occ.firstUserPromptBinding
	}
	switch workload {
	case "implementation_long":
		switch step {
		case 2:
			return occ.catModFirstBinding
		case totalCoord - 3:
			return occ.writeImplBinding
		case totalCoord - 2, totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadBinding(workload, step, occ)
		}
	case "restart_mid_session":
		switch step {
		case 2:
			return occ.catModFirstBinding
		case 151, totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadBinding(workload, step, occ)
		}
	case "review_short":
		switch step {
		case 2:
			return occ.catModFirstBinding
		case totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadBinding(workload, step, occ)
		}
	default:
		capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
		return capTok
	}
}

// pc11ScriptedCoordinatorTurnFitBindingTokens returns the publisher-projected
// compaction.EstimateMessagesTokens size for coordinator step `step` (matching
// assembly/engine.go:352 -> request_fit.go:103, excluding pre-history AGENTS.md).
func pc11ScriptedCoordinatorTurnFitBindingTokens(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	if step == 1 {
		return occ.firstUserPromptBinding
	}
	switch workload {
	case "implementation_long":
		switch step {
		case 2:
			return occ.catModFirstFitBinding
		case totalCoord - 3:
			return occ.writeImplFitBinding
		case totalCoord - 2, totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadFitBinding(workload, step, occ)
		}
	case "restart_mid_session":
		switch step {
		case 2:
			return occ.catModFirstFitBinding
		case 151, totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadFitBinding(workload, step, occ)
		}
	case "review_short":
		switch step {
		case 2:
			return occ.catModFirstFitBinding
		case totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadFitBinding(workload, step, occ)
		}
	default:
		capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
		return capTok
	}
}

// pc11ScriptedCoordinatorTurnOAIToolExtra returns the exact per-tool OpenAI
// wire tool_call JSON framing delta (wire_openai.go:183-190) for the tool
// call(s) arriving at coordinator step `step`: 0 for opener (step 1) and
// restart Boot 2 (step 151), per-tool measured deltas for request_tools,
// 3x parallel task dispatch, update_progress, write command, recall index/record,
// and command reads.
func pc11ScriptedCoordinatorTurnOAIToolExtra(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	if step <= 1 {
		return 0
	}
	switch workload {
	case "worker_fanout":
		switch step {
		case 2:
			if occ.openaiRequestToolsDelta > 0 {
				return occ.openaiRequestToolsDelta
			}
			return occ.openaiToolCallDelta
		case 3:
			if occ.openaiFanoutDispatch3Delta > 0 {
				return occ.openaiFanoutDispatch3Delta
			}
			return 3 * occ.openaiToolCallDelta
		case 4:
			if occ.openaiWaitDelta > 0 {
				return occ.openaiWaitDelta
			}
			return occ.openaiToolCallDelta
		default:
			if occ.openaiFanoutUpdProgDelta > 0 {
				return occ.openaiFanoutUpdProgDelta
			}
			if occ.openaiUpdateProgressDelta > 0 {
				return occ.openaiUpdateProgressDelta
			}
			return occ.openaiToolCallDelta
		}
	case "implementation_long":
		switch step {
		case totalCoord - 3:
			if occ.openaiWriteImplDelta > 0 {
				return occ.openaiWriteImplDelta
			}
		case totalCoord - 2:
			if occ.openaiUpdateProgressDelta > 0 {
				return occ.openaiUpdateProgressDelta
			}
		case totalCoord - 1:
			if occ.openaiRecallIndexDelta > 0 {
				return occ.openaiRecallIndexDelta
			}
		case totalCoord:
			if occ.openaiRecallRecordDelta > 0 {
				return occ.openaiRecallRecordDelta
			}
		}
		return occ.openaiToolCallDelta
	case "restart_mid_session":
		switch step {
		case 151:
			return 0
		case totalCoord - 1:
			if occ.openaiRecallIndexDelta > 0 {
				return occ.openaiRecallIndexDelta
			}
		case totalCoord:
			if occ.openaiRecallRecordDelta > 0 {
				return occ.openaiRecallRecordDelta
			}
		}
		return occ.openaiToolCallDelta
	default: // review_short
		switch step {
		case totalCoord - 1:
			if occ.openaiRecallIndexDelta > 0 {
				return occ.openaiRecallIndexDelta
			}
		case totalCoord:
			if occ.openaiRecallRecordDelta > 0 {
				return occ.openaiRecallRecordDelta
			}
		}
		return occ.openaiToolCallDelta
	}
}

// pc11ScriptedCoordinatorTurnReqEstTCDelta computes the exact
// modelcall.EstimateRequestInput (request_budget.go:44-60) marshaled ToolCalls
// JSON overhead over compaction.EstimateMessagesTokens for each scripted
// coordinator turn's actual tool call(s) and wire call-ID shape.
// pc11ScriptedWriteImplArgsJSON marshals the scripted implementation_long write
// command arguments through encoding/json.Marshal (matching anthropic_wire.go,
// openai.go, and compaction/tokens.go:154), which HTML-escapes '>' as '\u003e'.
func pc11ScriptedWriteImplArgsJSON(windowMode string) (string, error) {
	writeCmd := fmt.Sprintf("printf 'package h48pkg\\n// applied %s\\n' > pkg/impl_applied.go", windowMode)
	raw, err := json.Marshal(map[string]any{"command": writeCmd})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func pc11ScriptedCoordinatorTurnToolCalls(workload, windowMode string, step, totalCoord, modIdx int) []api.ToolCall {
	if step <= 1 || (workload == "restart_mid_session" && step == 151) {
		return nil
	}
	const (
		synthHostCallID  = "call_00000001"
		synthRecallMsgID = "00000000-0000-4000-8000-000000000001"
	)
	n := step - 1
	switch workload {
	case "worker_fanout":
		switch step {
		case 2:
			return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_load_task", Name: "request_tools", Args: map[string]any{"need": "task"}}}
		case 3:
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
		case 4:
			return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_wait_workers", Name: "wait", Args: map[string]any{
				"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			}}}
		default:
			return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_progress_done", Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p1", "state": "done"}},
				"acknowledge_results": []string{
					"00000000-0000-4000-8000-000000000091",
					"00000000-0000-4000-8000-000000000092",
					"00000000-0000-4000-8000-000000000093",
				},
			}}}
		}
	case "implementation_long":
		switch step {
		case totalCoord - 3:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_write_%03d", n), Name: "command", Args: map[string]any{
				"command": fmt.Sprintf("printf 'package h48pkg\\n// applied %s\\n' > pkg/impl_applied.go", windowMode),
			}}}
		case totalCoord - 2:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_progress_%03d", n), Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p1", "state": "done"}},
			}}}
		case totalCoord - 1:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_rec_idx_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "search": "H48Anchor001"},
			}}}
		case totalCoord:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_rec_body_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "message_id": synthRecallMsgID, "source_seq": int64(8), "format": "record", "body_runes": 4096},
			}}}
		default:
			idx := max(1, modIdx)
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_%03d", idx), Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", idx)}}}
		}
	case "restart_mid_session":
		switch step {
		case totalCoord - 1:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_rb_rec_idx_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "search": "H48RestartAnchor001"},
			}}}
		case totalCoord:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_rb_rec_body_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "message_id": synthRecallMsgID, "source_seq": int64(6), "format": "record", "body_runes": 4096},
			}}}
		default:
			idx := max(1, modIdx)
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_rb_%03d", idx), Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", idx)}}}
		}
	default:
		switch step {
		case totalCoord - 1:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_rec_idx_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "search": "H48Anchor001"},
			}}}
		case totalCoord:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_rec_body_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "message_id": synthRecallMsgID, "source_seq": int64(6), "format": "record", "body_runes": 4096},
			}}}
		default:
			idx := max(1, modIdx)
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_%03d", idx), Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", idx)}}}
		}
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
// (canonical_window.go:353-369: max(1, len(body)) + len(json.Marshal(ToolCalls)))
// directly from independent scripted fixture bodies and tool calls.
func pc11ScriptedCoordinatorTurnBindingBytes(workload, windowMode string, step, totalCoord, modIdx, readBodyBytes int, occ pc11ScriptedOccurrenceSizes) int {
	if step <= 1 {
		return max(1, occ.firstUserPromptBytes)
	}
	if workload == "restart_mid_session" && step == 151 {
		return max(1, occ.restartCkptBytes) + max(1, occ.restartBoot2PromptBytes)
	}
	calls := pc11ScriptedCoordinatorTurnToolCalls(workload, windowMode, step, totalCoord, modIdx)
	tcBytes := pc11EstimateToolCallsMarshalBytes(calls)
	bodyBytes := readBodyBytes
	if bodyBytes <= 0 {
		switch workload {
		case "worker_fanout":
			switch step {
			case 2:
				bodyBytes = occ.requestToolsTaskBytes
			case 3:
				bodyBytes = occ.fanoutDispatch3Bytes
			case 4:
				bodyBytes = occ.fanoutWaitWakeBytes
			default:
				if occ.fanoutUpdateProgressBytes > 0 {
					bodyBytes = occ.fanoutUpdateProgressBytes
				} else {
					bodyBytes = occ.updateProgressBytes
				}
			}
		case "implementation_long":
			switch step {
			case totalCoord - 3:
				bodyBytes = occ.writeImplBytes
			case totalCoord - 2:
				bodyBytes = occ.updateProgressBytes
			case totalCoord - 1:
				bodyBytes = occ.recallIndexBytes
			case totalCoord:
				bodyBytes = occ.recallRecordBytes
			}
		default:
			switch step {
			case totalCoord - 1:
				bodyBytes = occ.recallIndexBytes
			case totalCoord:
				bodyBytes = occ.recallRecordBytes
			}
		}
	}
	return tcBytes + max(1, bodyBytes)
}


func pc11ScriptedStepInputRows(workload string, step int) int {
	if step == 1 {
		return 1
	}
	if workload == "worker_fanout" {
		switch step {
		case 3:
			return 4
		case 4:
			return 6 // wait call + wait result + 3 worker summaries + [host:loop-wake]
		}
	}
	return 2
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
