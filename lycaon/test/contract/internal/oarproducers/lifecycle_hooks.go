package oarproducers

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/evidence"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/actionenvelope"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"

	"github.com/lycaon/lycaon/pkg/api"
)

func joinActionCopy(fix, instead string) string {
	fix = strings.TrimSpace(fix)
	instead = strings.TrimSpace(instead)
	switch {
	case fix != "" && instead != "":
		return fix + "\n" + instead
	case fix != "":
		return fix
	default:
		return instead
	}
}

func (h *Harness) recordRefusal(emit func(FiredOutcome), anchor, evLabel string, cell AuthCell, ref *guidance.Refusal, checkClaims bool) {
	if ref == nil {
		return
	}
	fix := strings.TrimSpace(ref.Copy["fix"])
	actCopy := joinActionCopy(fix, ref.Copy["instead"])
	calls := extractRefusalNextCalls(ref)
	rule := h.ruleByAnchorAndCode(anchor, ref.Code().String())
	resolved, hasResolved := h.takeObservedNextSteps(rule)
	if actCopy != "" || len(calls) > 0 || (rule != nil && rule.NextSteps != nil) {
		emit(FiredOutcome{
			Anchor:           anchor,
			RuleID:           ref.Code().String(),
			EventLabel:       evLabel,
			Cell:             cell,
			FixCopy:          fix,
			ActionCopy:       actCopy,
			CheckClaims:      checkClaims && !cell.IsBoundary,
			NextCalls:        calls,
			HasResolvedSteps: hasResolved,
			StepsText:        resolved.Text,
			Steps:            buildFiredStepOutcomes(rule, resolved),
			ExercisedEdges:   h.snapshotExercisedEdges(),
		})
	}
}

func (h *Harness) drainAdvisoriesTo(emit func(FiredOutcome), anchor, evLabel string, cell AuthCell, checkClaims bool) {
	edges := h.snapshotExercisedEdges()
	for _, adv := range h.takeAdvisories() {
		if adv == nil {
			continue
		}
		fix := strings.TrimSpace(adv.Copy["fix"])
		actCopy := joinActionCopy(fix, adv.Copy["instead"])
		calls := extractDecisionNextCalls(adv)
		rule := h.ruleByAnchorAndCode(anchor, adv.Code.String())
		resolved, hasResolved := h.takeObservedNextSteps(rule)
		if actCopy != "" || len(calls) > 0 || (rule != nil && rule.NextSteps != nil) {
			emit(FiredOutcome{
				Anchor:           anchor,
				RuleID:           adv.Code.String(),
				EventLabel:       evLabel,
				Cell:             cell,
				WhatCopy:         strings.TrimSpace(adv.Copy["what"]),
				FixCopy:          fix,
				ActionCopy:       actCopy,
				CheckClaims:      checkClaims && !cell.IsBoundary,
				NextCalls:        calls,
				HasResolvedSteps: hasResolved,
				StepsText:        resolved.Text,
				Steps:            buildFiredStepOutcomes(rule, resolved),
				ExercisedEdges:   slices.Clone(edges),
			})
		}
	}
	h.clearObservedNextSteps()
}

func (h *Harness) runDoomLoopRejectedProducers(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	for idx, cell := range cells {
		if idx > 8 && !cell.IsBoundary && cell.Role != oar.SessionRoleWorker && idx%5 != 0 {
			continue
		}
		tool := "recall"
		if len(cell.Auth.Offered) > 0 {
			tool = cell.Auth.Offered[0]
		}
		sessID := fmt.Sprintf("doom-%d", idx)
		h.bindSession(sessID, cell)
		cctx := cell.Context(ctx, sessID)

		// Negative escalation at total=1.
		baseRef := guidance.NewRefusal(policycode.ToolArgsInvalid, "invalid args")
		_ = h.Policy.EscalateRepeatedCode(cctx, sessID, tool, baseRef, 1)
		h.EvalCount++
		// Positive escalation at total=3.
		esc := h.Policy.EscalateRepeatedCode(cctx, sessID, tool, baseRef, 3)
		h.EvalCount++
		h.recordRefusal(emit, oar.AnchorToolRejected, "doom.code_repeat[3]", cell, esc, len(cell.Auth.Offered) > 0)

		// Negative repeat at count=1.
		_, _ = h.Policy.FormatDoomLoopReject(cctx, sessID, tool, nil, 1, "")
		h.EvalCount++
		// Repeat with handle and without handle.
		if slices.Contains(cell.Auth.Offered, "command_output") || cell.IsBoundary {
			refH, _ := h.Policy.FormatDoomLoopReject(cctx, sessID, "command_output", map[string]any{"handle": "cmd-1"}, 9, "")
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorToolRejected, "doom.repeat[handle]", cell, refH, slices.Contains(cell.Auth.Offered, "command_output"))
		}
		refNoH, _ := h.Policy.FormatDoomLoopReject(cctx, sessID, tool, map[string]any{"query": "x"}, 9, "")
		h.EvalCount++
		h.recordRefusal(emit, oar.AnchorToolRejected, "doom.repeat[plain]", cell, refNoH, len(cell.Auth.Offered) > 0)
		// Deferred-unactivated branch on repeat; only a coordinator turn has
		// deferred tools to count (policyfacts.DeferredUnactivatedCount).
		if cell.Role == oar.SessionRoleWorker {
			continue
		}
		_, blkDef, _ := h.Policy.Block(cctx, oar.AnchorToolRejected, cell.Session(sessID), tool, nil, func(gc *oar.GuardContext) error {
			gc.Counters.RepeatCount = 9
			gc.Counters.DeferredUnactivated = 2
			return nil
		})
		h.EvalCount++
		_ = blkDef
		h.drainAdvisoriesTo(emit, oar.AnchorToolRejected, "doom.repeat[def]", cell, len(cell.Auth.Offered) > 0)
	}
}

// RunLifecycleHookProducers executes production hook producers indexed by their
// lifecycle anchor across coordinator, worker, and boundary cells. It hands
// each outcome to emit as it fires and keeps none.
func (h *Harness) RunLifecycleHookProducers(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) error {
	ctx, restore := h.observeNextSteps(ctx)
	defer restore()
	holds, err := CloseoutHolds()
	if err != nil {
		return err
	}
	byAnchor := map[string]func(context.Context, []AuthCell, func(FiredOutcome)){
		oar.AnchorSessionPreInvoke:     h.runSessionPreInvokeHook,
		oar.AnchorCoordinatorPreInvoke: h.runCoordinatorPreInvokeHook,
		oar.AnchorContentOutput:        h.runContentOutputHook,
		oar.AnchorToolPost:             h.runToolPostHook,
		oar.AnchorReferencePublication: h.runPublicationHook,
		oar.AnchorCredentialAssignment: h.runCredentialAssignmentHook,
		oar.AnchorCoordinatorCloseoutCheck: func(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
			h.runCoordinatorCloseoutHook(ctx, cells, holds, emit)
		},
		oar.AnchorWorkerReportCheck:      h.runWorkerReportHook,
		oar.AnchorCoordinatorMidTurnNote: h.runCoordinatorMidTurnNoteHook,
		oar.AnchorCoordinatorPostTurn:    h.runCoordinatorPostTurnHook,
	}
	anchors := make([]string, 0, len(byAnchor))
	for a := range byAnchor {
		anchors = append(anchors, a)
	}
	slices.Sort(anchors)
	for _, a := range anchors {
		byAnchor[a](ctx, cells, emit)
	}
	return nil
}

func (h *Harness) runSessionPreInvokeHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	for idx, cell := range cells {
		if idx > 8 && !cell.IsBoundary {
			continue
		}
		sessID := fmt.Sprintf("sess-pre-%d", idx)
		h.bindSession(sessID, cell)
		sess := cell.Session(sessID)
		cctx := cell.Context(ctx, sessID)
		_, _, _ = h.Policy.Block(cctx, oar.AnchorSessionPreInvoke, sess, "task", nil, func(gc *oar.GuardContext) error {
			gc.Workers.AskWorkerWrites = false
			return nil
		})
		h.EvalCount++
		ref, _, _ := h.Policy.Block(cctx, oar.AnchorSessionPreInvoke, sess, "task", nil, func(gc *oar.GuardContext) error {
			gc.Workers.AskWorkerWrites = true
			return nil
		})
		h.EvalCount++
		h.recordRefusal(emit, oar.AnchorSessionPreInvoke, "session.pre_invoke/ask_writes", cell, ref, slices.Contains(cell.Auth.Offered, "task"))
	}
}

func (h *Harness) runCoordinatorPreInvokeHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	for idx, cell := range cells {
		if cell.Role == oar.SessionRoleWorker {
			continue
		}
		sessID := fmt.Sprintf("coord-pre-%d", idx)
		h.bindSession(sessID, cell)
		sess := cell.Session(sessID)
		cctx := cell.Context(ctx, sessID)

		// Negative clean pre_invoke witness (records #when == false for all coordinator.pre_invoke rules).
		_, _, _ = h.Policy.Block(cctx, oar.AnchorCoordinatorPreInvoke, sess, "command", nil, func(gc *oar.GuardContext) error {
			gc.Workers.ScopeMode = "write"
			guard.ObserveProgressMissingBeforeDispatch(sess, false, "command", false, gc)
			return nil
		})
		h.EvalCount++

		// Progress-gated dispatch / reconciliation using an actually offered gated tool on cell.
		gatedTool := pickProgressGatedTool(cell)
		if gatedTool != "" || cell.IsBoundary {
			tName := gatedTool
			if tName == "" {
				tName = "task"
			}
			refPM, _, _ := h.Policy.Block(cctx, oar.AnchorCoordinatorPreInvoke, sess, tName, nil, func(gc *oar.GuardContext) error {
				if gc.Workers.ProfileMutationCapable {
					gc.Workers.ScopeMode = "write"
				}
				guard.ObserveProgressMissingBeforeDispatch(sess, true, tName, false, gc)
				return nil
			})
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorCoordinatorPreInvoke, "coordinator.pre_invoke/progress_missing", cell, refPM, gatedTool != "")

			refPR, _, _ := h.Policy.Block(cctx, oar.AnchorCoordinatorPreInvoke, sess, tName, nil, func(gc *oar.GuardContext) error {
				if gc.Workers.ProfileMutationCapable {
					gc.Workers.ScopeMode = "write"
				}
				gc.Progress.ProgressClosureArmed = true
				gc.Progress.ProgressGatedTool = true
				return nil
			})
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorCoordinatorPreInvoke, "coordinator.pre_invoke/progress_reconcile", cell, refPR, gatedTool != "")
		}

		if slices.Contains(cell.Auth.Offered, "pack_board") || cell.IsBoundary {
			refB, _, _ := h.Policy.Block(cctx, oar.AnchorCoordinatorPreInvoke, sess, "pack_board", nil, func(gc *oar.GuardContext) error {
				gc.Workflow.BatchPhase = "synthesize"
				gc.Workflow.BatchClosed = false
				return nil
			})
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorCoordinatorPreInvoke, "coordinator.pre_invoke/batch_wrong_phase", cell, refB, slices.Contains(cell.Auth.Offered, "pack_board"))
		}
		if slices.Contains(cell.Auth.Offered, "command") || cell.IsBoundary {
			refO, _, _ := h.Policy.Block(cctx, oar.AnchorCoordinatorPreInvoke, sess, "command", nil, func(gc *oar.GuardContext) error {
				gc.Workers.PathIsWorkerBranch = true
				return nil
			})
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorCoordinatorPreInvoke, "coordinator.pre_invoke/overlay_path", cell, refO, slices.Contains(cell.Auth.Offered, "command"))
		}
		if slices.Contains(cell.Auth.Offered, "task") || cell.IsBoundary {
			refS, _, _ := h.Policy.Block(cctx, oar.AnchorCoordinatorPreInvoke, sess, "task", nil, func(gc *oar.GuardContext) error {
				if cell.IsBoundary {
					gc.Workers.ProfileMutationCapable = true
				}
				gc.Workers.ScopeMode = "read"
				return nil
			})
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorCoordinatorPreInvoke, "coordinator.pre_invoke/task_scope", cell, refS, slices.Contains(cell.Auth.Offered, "task"))
		}
		if slices.Contains(cell.Auth.Offered, "wait") || cell.IsBoundary {
			h.waitAfterUnpublishedUpdate(cctx, emit, cell, sess)
		}
	}
}

// waitAfterUnpublishedUpdate crosses what the unpublished update held with the
// handles it could have cited and whether the host could read its evidence.
func (h *Harness) waitAfterUnpublishedUpdate(ctx context.Context, emit func(FiredOutcome), cell AuthCell, sess *api.Session) {
	observed := [][]string{nil}
	for _, tool := range []string{"task", "read"} {
		if slices.Contains(cell.Auth.Offered, tool) {
			observed = append(observed, []string{tool + "#1"})
		}
	}
	for _, text := range []string{"Waiting on the worker.", "Waiting on the worker [task#9]."} {
		for _, handles := range observed {
			for _, unreadable := range []bool{false, true} {
				history := []api.Message{
					{ID: "result", Role: api.MessageRoleTool, EvidenceHandles: handles},
					{ID: "update", Role: api.MessageRoleAssistant, Content: text, ToolCalls: []api.ToolCall{{ID: "call", Name: "wait"}}},
				}
				refusal, _, _ := h.Policy.Block(ctx, oar.AnchorCoordinatorPreInvoke, sess, "wait", nil, func(gc *oar.GuardContext) error {
					guard.ObserveWaitVisibility(sess, history, "wait", true, gc)
					gc.Session.MidTurnEvidenceUnreadable = unreadable
					return nil
				})
				h.EvalCount++
				h.recordRefusal(emit, oar.AnchorCoordinatorPreInvoke, "coordinator.pre_invoke/wait_hidden_text", cell, refusal, slices.Contains(cell.Auth.Offered, "wait"))
			}
		}
	}
}

func pickProgressGatedTool(cell AuthCell) string {
	for _, cand := range []string{"task", "promote_overlay"} {
		if slices.Contains(cell.Auth.Offered, cand) {
			return cand
		}
	}
	if slices.Contains(cell.Auth.Offered, "command") && cell.Auth.Reader.Held()[toolcontract.ReachCommandMutation] {
		return "command"
	}
	return ""
}

func (h *Harness) runContentOutputHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	obsVariants := []oar.ContentObservation{
		{TextAction: actionenvelope.Observation{Tools: []string{"recall", "read", "command"}, Fenced: true}},
		{TextAction: actionenvelope.Observation{Tools: []string{"ask_user", "task", "command"}, Fenced: false}},
		{TextAction: actionenvelope.Observation{Tools: []string{"nonexistent_tool"}, Fenced: true}},
	}
	cleanObs := oar.ContentObservation{Segments: []oar.ContentSegment{{Content: "Done.", Role: "assistant", Origin: "model", Authority: "none", TrustTier: "trusted"}}}
	for idx, cell := range cells {
		if idx > 8 && !cell.IsBoundary && cell.Role != oar.SessionRoleWorker && idx%5 != 0 {
			continue
		}
		sessID := fmt.Sprintf("content-%d", idx)
		h.bindSession(sessID, cell)
		sess := cell.Session(sessID)
		cctx := cell.Context(ctx, sessID)
		if idx == 0 {
			_, _, _ = h.Policy.ContentBlock(cctx, sess, oar.AnchorContentOutput, cleanObs, "Done.", nil)
			h.EvalCount++
		}
		for vIdx, obs := range obsVariants {
			ref, _, _ := h.Policy.ContentBlock(cctx, sess, oar.AnchorContentOutput, obs, "", nil)
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorContentOutput, fmt.Sprintf("content.output[%d]", vIdx), cell, ref, len(cell.Auth.Offered) > 0)
		}
	}
}

func (h *Harness) runToolPostHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	refusalSets := sandboxRefusalSets
	for idx, cell := range cells {
		hasCapRunner := cell.Reach.AcceptsField("command", "capability_request")
		hasCmd := slices.Contains(cell.Auth.Offered, "command")
		terminalTool := ""
		for _, tool := range []string{"terminal_read", "terminal_send", "terminal_open", "terminal_snapshot", "terminal_close"} {
			if cell.Reach.Status(tool) == toolreach.Callable {
				terminalTool = tool
				break
			}
		}
		if !hasCapRunner && !hasCmd && terminalTool == "" && !cell.IsBoundary {
			continue
		}
		sessID := fmt.Sprintf("post-%d", idx)
		h.bindSession(sessID, cell)
		sess := cell.Session(sessID)
		cctx := cell.Context(ctx, sessID)
		if idx == 0 {
			_ = h.takeAdvisories()
			_, _ = h.Policy.AfterTool(cctx, sess, "command", map[string]any{"command": "ls"}, "ok", 1, guidance.ToolResultFacts{
				Confine: confine.Observation{Applied: true},
			})
			h.EvalCount++
			_ = h.takeAdvisories()
		}
		if terminalTool != "" {
			for _, refs := range [][]confine.SandboxRefusal{nil, refusalSets[0], refusalSets[3]} {
				_ = h.takeAdvisories()
				_, _ = h.Policy.AfterTool(cctx, sess, terminalTool, nil, "ok", 1, guidance.ToolResultFacts{
					Confine: confine.Observation{
						Applied: true, Running: true,
						Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: refs},
					},
				})
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorToolPost, "tool.post_invoke/"+terminalTool, cell, true)
			}
		}
		if hasCapRunner || cell.IsBoundary {
			for rIdx, refs := range refusalSets {
				for _, state := range []struct {
					running bool
					handle  string
					refused string
				}{
					{true, runningJob, ""}, {true, "", ""}, {true, runningJob, "failed"}, {true, "", "failed"},
					{false, "", ""}, {false, "", "failed"}, {false, "", "stopped"},
				} {
					running := state.running
					if rIdx > 0 && !running && idx > 3 && !cell.IsBoundary {
						continue
					}
					toolName := "command"
					if rIdx == len(refusalSets)-1 && slices.Contains(cell.Auth.Offered, "command_output") {
						toolName = "command_output"
					}
					_ = h.takeAdvisories()
					facts := guidance.ToolResultFacts{
						Confine: confine.Observation{
							Applied: true, Running: running, RunningHandle: state.handle,
							Refusals: confine.SandboxRefusals{Refusals: refs},
						},
					}
					if len(refs) > 0 {
						endRefusedProgram(&facts.Confine, state.refused)
					}
					_, _ = h.Policy.AfterTool(cctx, sess, toolName, map[string]any{"command": "run"}, "ok", 1, facts)
					h.EvalCount++
					h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/confine[%d,run=%t,job=%s,refused program=%s]", rIdx, running, state.handle, state.refused), cell, hasCapRunner)
					if running || toolName != "command" {
						continue
					}
					_, _ = h.Policy.AfterTool(cctx, sess, toolName, map[string]any{"command": "run | verify"}, "ok", 1, facts.WithCode(policycode.VerifyUnverifiable))
					h.EvalCount++
					h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/confined check[%d]", rIdx), cell, hasCapRunner)
				}
			}
		}
		if hasCapRunner || cell.IsBoundary {
			for rIdx, reviews := range AccessReviewSets {
				if len(reviews) == 0 {
					continue
				}
				observed := confine.Observation{Applied: true, Reviews: reviews, Refusals: confine.SandboxRefusals{Refusals: slices.Concat(refusalSets...)}}
				endRefusedProgram(&observed, "failed")
				_ = h.takeAdvisories()
				_, _ = h.Policy.AfterTool(cctx, sess, "command", map[string]any{"command": "run"}, "ok", 1, guidance.ToolResultFacts{Confine: observed})
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/access_review[%d]", rIdx), cell, hasCapRunner)
			}
		}
		for _, tool := range []string{"command", "command_output"} {
			if !slices.Contains(cell.Auth.Offered, tool) {
				continue
			}
			for sIdx, settled := range SettledStates() {
				for _, outputOpen := range []bool{false, true} {
					_ = h.takeAdvisories()
					_, _ = h.Policy.AfterTool(cctx, sess, tool, map[string]any{"command": "run"}, "ok", 1, guidance.ToolResultFacts{
						Confine: confine.Observation{Applied: settled.Sandboxed, Settled: settled, OutputLeftOpen: outputOpen},
					})
					h.EvalCount++
					h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/%s settled[%d,output open=%t]", tool, sIdx, outputOpen), cell, true)
				}
			}
		}
		for _, tool := range []string{"page_act", "page_snapshot", "capture_page"} {
			if !slices.Contains(cell.Auth.Offered, tool) {
				continue
			}
			_ = h.takeAdvisories()
			_, _ = h.Policy.AfterTool(cctx, sess, tool, map[string]any{}, "ok", 1, guidance.ToolResultFacts{}.WithFeedback(policycode.PageNavigationPending, map[string]any{
				"navigation_pending": true, "navigation_method": "POST", "navigation_url": "http://127.0.0.1:3000/orders",
			}, nil))
			h.EvalCount++
			h.drainAdvisoriesTo(emit, oar.AnchorToolPost, "tool.post_invoke/"+tool+" navigation pending", cell, true)
		}
		if hasCmd || cell.IsBoundary {
			for lIdx, facts := range LeftOutFacts() {
				_ = h.takeAdvisories()
				_, _ = h.Policy.AfterTool(cctx, sess, "command", map[string]any{"command": "run"}, "ok", 1, facts)
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/left_out[%d]", lIdx), cell, hasCmd)
			}
			for _, code := range []policycode.Code{policycode.GitNoRepositoryOnWriteLeg, policycode.HttpRequestWebPage, policycode.GitChangeNotInHistory} {
				_ = h.takeAdvisories()
				_, _ = h.Policy.AfterTool(cctx, sess, "command", map[string]any{"command": "ls"}, "ok", 1, guidance.ToolResultFacts{
					Codes: []policycode.Code{code}, Feedback: []api.ToolFeedback{{Code: code.String(), Details: map[string]any{"url": "https://example.com", "detail": "git commit"}}},
				})
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorToolPost, "tool.post_invoke/"+code.String(), cell, hasCmd)
			}
			for _, written := range []bool{false, true} {
				_ = h.takeAdvisories()
				_, _ = h.Policy.AfterTool(cctx, sess, "command", map[string]any{"command": "viewer"}, "ok", 1, guidance.ToolResultFacts{}.WithFeedback(policycode.SnapshotProgramRunning, map[string]any{
					"snapshot_program_running": true, "snapshot_written": written, "env_var": "APP_SNAPSHOT", "path": "/scratch/snapshot-1.png", "live_command_handles": []string{"cmd-1"},
				}, nil))
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/snapshot program running, written=%t", written), cell, hasCmd)
			}
			_ = h.takeAdvisories()
			_, _ = h.Policy.AfterTool(cctx, sess, "command", map[string]any{"command": "ls"}, "ok", 4, guidance.ToolResultFacts{})
			h.EvalCount++
			h.drainAdvisoriesTo(emit, oar.AnchorToolPost, "tool.post_invoke/doom_warn", cell, hasCmd)
			if slices.Contains(cell.Auth.Offered, "command_output") || cell.IsBoundary {
				_ = h.takeAdvisories()
				_, _ = h.Policy.AfterTool(cctx, sess, "command_output", map[string]any{"handle": "cmd-1"}, "ok", 4, guidance.ToolResultFacts{})
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorToolPost, "tool.post_invoke/doom_warn_handle", cell, slices.Contains(cell.Auth.Offered, "command_output"))
			}
		}
		h.runUnmatchedEdits(cctx, sess, cell, emit)
		h.runSyntaxFindings(cctx, sess, cell, emit)
		h.runLeftOutFiles(cctx, sess, cell, emit)
		h.runRowSecrets(cctx, sess, cell, emit)
		if slices.Contains(cell.Auth.Offered, "python") || hasCmd || cell.IsBoundary {
			_ = h.takeAdvisories()
			outsideFacts := guidance.ToolResultFacts{}.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
				Summary: &pythonruntime.OutsidePathSummary{
					Attempts: 2,
					Samples: []pythonruntime.OutsidePathSample{{
						Path:   "/etc/hosts",
						PathID: sha256.Sum256([]byte("/etc/hosts")),
					}},
					Looked: []pythonruntime.OutsidePathSample{{
						Path:   "/opt/data.csv",
						PathID: sha256.Sum256([]byte("/opt/data.csv")),
					}},
				},
				FolderVars: []string{"repo"},
			})
			if slices.Contains(cell.Auth.Offered, "python") || cell.IsBoundary {
				_, _ = h.Policy.AfterTool(cctx, sess, "python", map[string]any{"code": "open('/etc/hosts')"}, "ok", 1, outsideFacts)
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorToolPost, "tool.post_invoke/python_outside_paths", cell, slices.Contains(cell.Auth.Offered, "python"))
			} else {
				_, _ = h.Policy.AfterTool(cctx, sess, "command", map[string]any{"command": "python3 -c \"open('/etc/hosts')\""}, "ok", 1, outsideFacts)
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorToolPost, "tool.post_invoke/command_python_outside_paths", cell, hasCmd)
			}
		}
	}
}

const defaultReferenceStream = "stdout"

// PublicationFacts supplies a published stream to the production post-tool hook.
func PublicationFacts(stream string) guidance.ToolResultFacts {
	return guidance.ToolResultFacts{}.WithPythonReferencePlaces(guidance.PythonReferencePlaces{ExecutionID: "run", Places: []pythonruntime.ReferencePlace{{Kind: stream, Count: 1}}})
}

func (h *Harness) runPublicationHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	for idx, cell := range cells {
		sessID := fmt.Sprintf("publication-%d", idx)
		h.bindSession(sessID, cell)
		for _, tool := range []string{"python", "command"} {
			offered := slices.Contains(cell.Auth.Offered, tool)
			if !offered && !cell.IsBoundary {
				continue
			}
			_ = h.takeAdvisories()
			h.resetExercisedEdges()
			_, _ = h.Policy.AfterTool(cell.Context(ctx, sessID), cell.Session(sessID), tool, nil, "ok", 1, PublicationFacts(defaultReferenceStream))
			h.EvalCount++
			h.drainAdvisoriesTo(emit, oar.AnchorReferencePublication, oar.AnchorReferencePublication+"/"+tool, cell, offered)
		}
	}
}

func (h *Harness) runCredentialAssignmentHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	if len(cells) > 0 {
		harvSess := cells[0].Session("cred-harvest-neg")
		h.bindSession(harvSess.ID, cells[0])
		harvVal := "foxtrot_golf_hotel_india_123456"
		h.Harvest.Harvest(secretharvest.ContainerRead{RootSessionID: harvSess.ID, Container: ".env", Content: []byte("SERVICE_SECRET=" + harvVal + "\n")})
		_ = h.takeAdvisories()
		_, _ = h.Policy.AfterTool(cells[0].Context(ctx, harvSess.ID), harvSess, "write", map[string]any{"content": "SERVICE_SECRET=" + harvVal + "\n"}, "ok", 1, guidance.ToolResultFacts{})
		h.EvalCount++
		_ = h.takeAdvisories()
	}
	for idx, cell := range cells {
		sessID := fmt.Sprintf("cred-%d", idx)
		h.bindSession(sessID, cell)
		sess := cell.Session(sessID)
		cctx := cell.Context(ctx, sessID)
		_ = h.takeAdvisories()
		h.resetExercisedEdges()
		_, _ = h.Policy.AfterTool(cctx, sess, "write", map[string]any{"content": fmt.Sprintf("API_TOKEN=alpha_bravo_charlie_delta_%06d\n", idx)}, "ok", 1, guidance.ToolResultFacts{})
		h.EvalCount++
		h.drainAdvisoriesTo(emit, oar.AnchorCredentialAssignment, "credential.assignment/strong", cell, len(cell.Auth.Offered) > 0)

		_ = h.takeAdvisories()
		h.resetExercisedEdges()
		_, _ = h.Policy.AfterTool(cctx, sess, "write", map[string]any{"content": fmt.Sprintf("MYSQL_PASSWORD=password%d\n", idx%3)}, "ok", 1, guidance.ToolResultFacts{})
		h.EvalCount++
		h.drainAdvisoriesTo(emit, oar.AnchorCredentialAssignment, "credential.assignment/weak", cell, len(cell.Auth.Offered) > 0)
	}
}

func (h *Harness) runCoordinatorCloseoutHook(ctx context.Context, cells []AuthCell, holds []CloseoutHold, emit func(FiredOutcome)) {
	for idx, cell := range cells {
		if cell.Role == oar.SessionRoleWorker {
			continue
		}
		sessID := fmt.Sprintf("closeout-%d", idx)
		h.bindSession(sessID, cell)
		sess := cell.Session(sessID)
		cctx := cell.Context(ctx, sessID)
		if idx == 0 {
			_, _ = h.Policy.FinishBlock(cctx, sess, func(gc *oar.GuardContext) error {
				gc.Progress.VerifyRequired, gc.Progress.VerifierPass = true, true
				return nil
			})
			h.EvalCount++
		}
		cited := citedRecordFacts(sessID, cell)
		closeoutCases := []struct {
			name string
			fn   func(*oar.GuardContext) error
		}{
			{"criteria_unmet_all", func(gc *oar.GuardContext) error {
				gc.PutRejectData("COORDINATOR_CRITERIA_UNMET", map[string]any{
					"grounding_verdict":         "COORDINATOR_CRITERIA_UNMET",
					"closeout_unstarted":        true,
					"workflow_work_id":          "w1",
					"worker":                    "impl-1",
					"overlay_id":                "res-1",
					"closeout_criteria_unmet":   true,
					"closeout_changes_pending":  true,
					"closeout_changes_shelved":  true,
					"closeout_changes_rejected": true,
				})
				return nil
			}},
			{"criteria_unmet_empty", func(gc *oar.GuardContext) error {
				gc.PutRejectData("COORDINATOR_CRITERIA_UNMET", map[string]any{
					"grounding_verdict":         "COORDINATOR_CRITERIA_UNMET",
					"closeout_unstarted":        false,
					"workflow_work_id":          "",
					"closeout_criteria_unmet":   false,
					"closeout_changes_pending":  false,
					"closeout_changes_shelved":  false,
					"closeout_changes_rejected": false,
				})
				return nil
			}},
			{"ungrounded_claim", func(gc *oar.GuardContext) error {
				gc.PutRejectData("COORDINATOR_UNGROUNDED_CLAIM", map[string]any{
					"grounding_verdict": "COORDINATOR_UNGROUNDED_CLAIM",
				})
				return nil
			}},
			{"citation_unverifiable", func(gc *oar.GuardContext) error {
				gc.Grounding.CitationUnverifiable = true
				gc.ObservationData = map[string]any{"citation_file": `"$app/README.md"`}
				return nil
			}},
			{"citation_unverifiable_no_file", func(gc *oar.GuardContext) error {
				gc.Grounding.CitationUnverifiable = true
				return nil
			}},
			{"cited_record_unverifiable", func(gc *oar.GuardContext) error {
				gc.Grounding.CitationUnverifiable = true
				putCitedRecord(gc, cited, policycode.SynthCitationUnverifiable, policycode.InvestCitationUnverifiable)
				return nil
			}},
			{"handle_not_observed", func(gc *oar.GuardContext) error {
				gc.Grounding.UnobservedCitedHandles = []string{uncreditedHandle}
				putCitedRecord(gc, nil, policycode.SynthHandleNotInLegs, policycode.InvestHandleNotObserved)
				return nil
			}},
			{"cited_record_not_observed", func(gc *oar.GuardContext) error {
				gc.Grounding.UnobservedCitedHandles = []string{uncreditedHandle}
				putCitedRecord(gc, cited, policycode.SynthHandleNotInLegs, policycode.InvestHandleNotObserved)
				return nil
			}},
			{"pending_overlays", func(gc *oar.GuardContext) error {
				gc.Workers.PendingOverlayPromote = true
				gc.Rejection.RejectObservation = "closeout_pending_overlays"
				gc.ObservationData = map[string]any{"worker": "impl-1", "overlay_id": "res-1"}
				return nil
			}},
			{"gates_open", func(gc *oar.GuardContext) error {
				gc.Workers.WorkersIdle, gc.Workflow.CloseoutGatesOpen = true, true
				return nil
			}},
			{"progress_open", func(gc *oar.GuardContext) error {
				gc.Workers.WorkersIdle, gc.Progress.ProgressOpenItems = true, 2
				return nil
			}},
			{"review_verdict_missing", func(gc *oar.GuardContext) error {
				gc.Workers.WorkersIdle, gc.Workflow.ReviewVerdictGateOpen = true, true
				return nil
			}},
		}
		for _, hold := range holds {
			closeoutCases = append(closeoutCases, struct {
				name string
				fn   func(*oar.GuardContext) error
			}{hold.Name, func(gc *oar.GuardContext) error { hold.Observe(gc); return nil }})
		}
		for _, tc := range closeoutCases {
			ref, _ := h.Policy.FinishBlock(cctx, sess, tc.fn)
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorCoordinatorCloseoutCheck, "closeout/"+tc.name, cell, ref, len(cell.Auth.Offered) > 0)
		}
	}
}

func (h *Harness) runWorkerReportHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	var parentCoordReach = cells[0].Reach
	for _, c := range cells {
		if c.Role == oar.SessionRoleCoordinator && slices.Contains(c.Auth.Offered, "instruct_worker") && slices.Contains(c.Auth.Offered, "task") {
			parentCoordReach = c.Reach
			break
		}
	}
	for idx, cell := range cells {
		if cell.Role != oar.SessionRoleWorker && !cell.IsBoundary {
			continue
		}
		wCell := cell
		wCell.Role = oar.SessionRoleWorker
		sessID := fmt.Sprintf("worker-rep-%d", idx)
		h.bindSession(sessID, wCell)
		sess := wCell.Session(sessID)
		cctx := wCell.Context(ctx, sessID)
		if idx == 0 {
			_, _ = workercompletion.EvaluateWorkerSummary(cctx, workercompletion.WorkerSummaryEvalInput{
				AgentType: "implementer", ChildSessionID: sessID, Pipeline: h.Pipeline, Reach: wCell.Reach,
				Report: workercompletion.WorkerCompletionReport{Brief: "Partial.", LegStatus: "partial"},
			})
			h.EvalCount++
		}
		_, _ = workercompletion.EvaluateWorkerSummary(cctx, workercompletion.WorkerSummaryEvalInput{
			AgentType: "implementer", ChildSessionID: sessID, Pipeline: h.Pipeline, Reach: wCell.Reach,
			Report: workercompletion.WorkerCompletionReport{Brief: "Done.", LegStatus: "complete"},
		})
		h.EvalCount++
		_, _ = workercompletion.EvaluateWorkerSummary(cctx, workercompletion.WorkerSummaryEvalInput{
			AgentType: "implementer", ChildSessionID: sessID, Pipeline: h.Pipeline, Reach: parentCoordReach,
			Report: workercompletion.WorkerCompletionReport{Brief: "Done.", LegStatus: "complete"},
		})
		h.EvalCount++
		_, _ = workercompletion.EvaluateWorkerSummary(cctx, workercompletion.WorkerSummaryEvalInput{
			AgentType: "scout", ChildSessionID: sessID, Pipeline: h.Pipeline, Reach: wCell.Reach,
			Report: workercompletion.WorkerCompletionReport{Brief: "Scouted.", LegStatus: "complete"},
		})
		h.EvalCount++

		cited := citedRecordFacts(sessID, wCell)
		workerChecks := []struct {
			name string
			fn   func(*oar.GuardContext) error
		}{
			{"report_required", func(gc *oar.GuardContext) error {
				gc.Rejection.RejectObservation = "worker_report_required"
				return nil
			}},
			{"summary_too_long", func(gc *oar.GuardContext) error { gc.Rejection.RejectObservation = "summary_too_long"; return nil }},
			{"implement_no_artifact", func(gc *oar.GuardContext) error {
				gc.Grounding.WorkerArtifactMeasured, gc.Grounding.WorkerArtifactPresent, gc.Workers.WorkerAttemptedMutation = true, false, true
				return nil
			}},
			{"scout_no_survey", func(gc *oar.GuardContext) error {
				gc.Workers.AgentIsScout = true
				return nil
			}},
			{"url_not_observed", func(gc *oar.GuardContext) error {
				gc.Grounding.UnobservedCitedURLs = []string{"https://example.com"}
				return nil
			}},
			{"handle_unknown", func(gc *oar.GuardContext) error {
				gc.Grounding.UnobservedCitedHandles = []string{uncreditedHandle}
				putCitedRecord(gc, nil, policycode.WorkerEvidenceHandleUnknown)
				return nil
			}},
			{"cited_record_unknown", func(gc *oar.GuardContext) error {
				gc.Grounding.UnobservedCitedHandles = []string{uncreditedHandle}
				putCitedRecord(gc, cited, policycode.WorkerEvidenceHandleUnknown)
				return nil
			}},
			{"page_measure_ungrounded", func(gc *oar.GuardContext) error { gc.Grounding.PageMeasureUngrounded = true; return nil }},
			{"surface_claim_ungrounded", func(gc *oar.GuardContext) error { gc.Grounding.SurfaceClaimUngrounded = true; return nil }},
		}
		for _, wc := range workerChecks {
			_ = h.takeAdvisories()
			ref, _, _ := h.Policy.Block(cctx, oar.AnchorWorkerReportCheck, sess, "complete_leg", nil, func(gc *oar.GuardContext) error {
				gc.ObserveWorkerSessionRole()
				gc.Grounding.WorkerSummaryPresent = true
				return wc.fn(gc)
			})
			h.EvalCount++
			h.recordRefusal(emit, oar.AnchorWorkerReportCheck, "worker.report/"+wc.name, wCell, ref, !cell.IsBoundary && len(wCell.Auth.Offered) > 0)
			h.drainAdvisoriesTo(emit, oar.AnchorWorkerReportCheck, "worker.report/"+wc.name, wCell, !cell.IsBoundary && len(wCell.Auth.Offered) > 0)
		}
	}
}

// mintedKind returns an evidence kind that the offered tools mint, or none.
func mintedKind(offered []string) string {
	held := make(map[string]bool, len(offered))
	for _, name := range offered {
		held[name] = true
	}
	minted, err := evidence.ActiveBinding().MintedKinds(held)
	if err != nil {
		return ""
	}
	if minted["command"] {
		return "command"
	}
	for _, kind := range slices.Sorted(maps.Keys(minted)) {
		if minted[kind] {
			return kind
		}
	}
	return ""
}

func (h *Harness) runCoordinatorMidTurnNoteHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	for idx, cell := range cells {
		if cell.Role == oar.SessionRoleWorker {
			continue
		}
		sessID := fmt.Sprintf("mid-%d", idx)
		h.bindSession(sessID, cell)
		sess := cell.Session(sessID)
		cctx := cell.Context(ctx, sessID)
		if idx == 0 {
			neg := oar.NewGuardContext()
			neg.Rejection.RejectObservation = "mid_turn_note_ungrounded"
			neg.Session.MidTurnCitationsRequired, neg.Session.MidTurnCitationAttempted = true, true
			_ = h.Policy.MidTurnNoteFeedback(cctx, sess, neg)
			h.EvalCount++
			_ = h.takeAdvisories()
		}
		samples := []string{""}
		if kind := mintedKind(cell.Auth.Offered); kind != "" {
			samples = append(samples, kind+"#4, "+kind+"#3")
		}
		for _, handles := range samples {
			for _, told := range []bool{false, true} {
				_ = h.takeAdvisories()
				uncited := oar.NewGuardContext()
				uncited.Rejection.RejectObservation = "mid_turn_note_ungrounded"
				uncited.Session.MidTurnCitationsRequired, uncited.Session.MidTurnUncitedTold = true, told
				if handles != "" {
					uncited.PutRejectData(policycode.MidTurnNoteUngrounded.String(), map[string]any{"observed_handles_sample": handles})
				}
				_ = h.Policy.MidTurnNoteFeedback(cctx, sess, uncited)
				h.EvalCount++
				h.drainAdvisoriesTo(emit, oar.AnchorCoordinatorMidTurnNote, fmt.Sprintf("mid_turn_note/mid_turn_note_ungrounded/handles=%t", handles != ""), cell, !told && len(cell.Auth.Offered) > 0)
			}
		}
		// What kept the text beside an admitted wait from the user.
		for _, withheld := range []string{"no_text", "uncited", "unresolved", "unreadable"} {
			_ = h.takeAdvisories()
			gc := oar.NewGuardContext()
			gc.Rejection.RejectObservation = guidance.MidTurnObservation(policycode.MidTurnNoteWaitFallback.String())
			gc.Session.MidTurnCitationsRequired = withheld == "uncited" || withheld == "unresolved"
			gc.Session.MidTurnCitationAttempted = withheld == "unresolved"
			gc.Session.MidTurnEvidenceUnreadable = withheld == "unreadable"
			if withheld == "unresolved" {
				gc.PutRejectData(policycode.MidTurnNoteWaitFallback.String(), guidance.OffenderHintData([]string{"read#9"}))
			}
			_ = h.Policy.MidTurnNoteFeedback(cctx, sess, gc)
			h.EvalCount++
			h.drainAdvisoriesTo(emit, oar.AnchorCoordinatorMidTurnNote, "mid_turn_note/wait_fallback/"+withheld, cell, len(cell.Auth.Offered) > 0)
		}
		for _, moot := range []bool{false, true} {
			_ = h.takeAdvisories()
			offender := "[read#3:9-2]"
			if moot {
				offender = "[cite: c1 => read#3:2-9]"
			}
			gc := oar.NewGuardContext()
			gc.Rejection.RejectObservation = guidance.MidTurnObservation(policycode.MidTurnNoteInvalidSyntax.String())
			gc.Session.MidTurnCitationAttempted, gc.Session.MidTurnRepairMoot = !moot, moot
			gc.PutRejectData(policycode.MidTurnNoteInvalidSyntax.String(), guidance.OffenderHintData([]string{offender}))
			_ = h.Policy.MidTurnNoteFeedback(cctx, sess, gc)
			h.EvalCount++
			h.drainAdvisoriesTo(emit, oar.AnchorCoordinatorMidTurnNote, fmt.Sprintf("mid_turn_note/invalid_syntax/repair_moot=%t", moot), cell, len(cell.Auth.Offered) > 0)
		}
		for _, facts := range []map[string]any{nil, citedRecordFacts(sessID, cell)} {
			_ = h.takeAdvisories()
			gc := oar.NewGuardContext()
			gc.Rejection.RejectObservation = guidance.MidTurnObservation(policycode.MidTurnNoteHandleUnground.String())
			gc.Session.MidTurnCitationsRequired, gc.Session.MidTurnCitationAttempted = true, true
			putCitedRecord(gc, facts, policycode.MidTurnNoteHandleUnground)
			_ = h.Policy.MidTurnNoteFeedback(cctx, sess, gc)
			h.EvalCount++
			h.drainAdvisoriesTo(emit, oar.AnchorCoordinatorMidTurnNote, "mid_turn_note/handle_unground", cell, len(cell.Auth.Offered) > 0)
		}
	}
}

func (h *Harness) runCoordinatorPostTurnHook(ctx context.Context, cells []AuthCell, emit func(FiredOutcome)) {
	for idx, cell := range cells {
		if cell.Role == oar.SessionRoleWorker {
			continue
		}
		sessID := fmt.Sprintf("post-turn-%d", idx)
		h.bindSession(sessID, cell)
		sess := cell.Session(sessID)
		cctx := cell.Context(ctx, sessID)
		if idx == 0 {
			h.resetExercisedEdges()
			_, _ = h.TurnGuards.AfterTurn(cctx, sess, "Summary ready.", true)
			h.EvalCount++
			_ = h.takeAdvisories()
		}

		// AmbientGroundingCoordinator.AfterPrompt with unsummarized worker job.
		missSessID := sessID + "-miss1"
		h.bindSession(missSessID, cell)
		h.WorkerQueue.SetJobs(missSessID, []api.WorkerTask{{ID: "job-1", Status: api.WorkerStatusComplete}})
		h.Transcripts.SetMessages(missSessID, nil)
		_ = h.takeAdvisories()
		h.resetExercisedEdges()
		_ = h.Ambient.AfterPrompt(cell.Context(ctx, missSessID), missSessID, nil)
		h.EvalCount++
		h.drainAdvisoriesTo(emit, oar.AnchorCoordinatorPostTurn, "post_turn/ungrounded[1]", cell, len(cell.Auth.Offered) > 0)

		// AmbientGroundingCoordinator.AfterPrompt with ungrounded audit and 0 missing summaries.
		auditSessID := sessID + "-miss0"
		h.bindSession(auditSessID, cell)
		h.WorkerQueue.SetJobs(auditSessID, nil)
		h.Transcripts.SetMessages(auditSessID, []api.Message{{
			ID:        "a1",
			Role:      api.MessageRoleAssistant,
			Content:   "Completed.",
			Grounding: &api.CitationGrounding{Traced: false, HintCode: policycode.AmbientUngroundedCompletion.String()},
		}})
		_ = h.takeAdvisories()
		h.resetExercisedEdges()
		_ = h.Ambient.AfterPrompt(cell.Context(ctx, auditSessID), auditSessID, nil)
		h.EvalCount++
		h.drainAdvisoriesTo(emit, oar.AnchorCoordinatorPostTurn, "post_turn/ungrounded[0]", cell, len(cell.Auth.Offered) > 0)

		_ = h.takeAdvisories()
		h.resetExercisedEdges()
		gc2 := oar.NewGuardContext()
		h.Policy.FillSessionFacts(cctx, gc2, sess, "", nil)
		gc2.Grounding.GroundingEscalated = true
		_, _ = h.Pipeline.EvaluateBlock(cctx, oar.AnchorCoordinatorPostTurn, gc2)
		h.EvalCount++
		h.drainAdvisoriesTo(emit, oar.AnchorCoordinatorPostTurn, "post_turn/escalated", cell, len(cell.Auth.Offered) > 0)
	}
}
