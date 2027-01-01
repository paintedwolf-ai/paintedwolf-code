package promptrender

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// folderRefusal is one state of a folder that recorded work belongs to.
type folderRefusal struct {
	code  policycode.Code
	tools []string
	label string
	data  map[string]any
}

// folderRefusals crosses what the recorded folder is to the chat, the state of
// that folder, the folder the chat uses now, and whether the work is named.
func folderRefusals() []folderRefusal {
	const recorded, used = "/work/web", "/work/copy/web"
	promote := []string{"promote_overlay"}
	worker := []string{"task", "instruct_worker"}
	var out []folderRefusal
	for _, named := range []bool{true, false} {
		for _, kind := range []string{"project_folder", "chat_worktree", "other"} {
			add := func(code policycode.Code, tools []string, status, now string, values map[string]any) {
				data := map[string]any{"path": recorded, "root_label": "web"}
				if kind != "other" {
					data[kind] = true
				}
				switch status {
				case "":
				case "unread":
					data["chat_folders_unread"] = true
				case "inaccessible":
					data["reason"] = "permission denied"
					fallthrough
				default:
					data["root_status"] = status
				}
				switch now {
				case "":
				case recorded:
					data["chat_uses_folder"] = true
				default:
					data["requested_path"] = now
				}
				if named {
					maps.Copy(data, values)
				}
				out = append(out, folderRefusal{code: code, tools: tools, data: data,
					label: fmt.Sprintf("%s:status=%s:now=%s:named=%t", kind, status, now, named)})
			}
			result := map[string]any{"overlay_id": "result-1", "worker": "parser-fix"}
			for _, now := range []string{used, ""} {
				add(policycode.OverlayPromoteTargetMismatch, promote, "", now, result)
			}
			for _, status := range []string{"missing", "inaccessible", "not a directory"} {
				for _, now := range []string{recorded, used, ""} {
					add(policycode.OverlayPromoteTargetUnavailable, promote, status, now, result)
				}
			}
			add(policycode.OverlayPromoteTargetUnavailable, promote, "unread", "", result)
			add(policycode.WorkerLaneWorkspaceMismatch, worker, "", used, map[string]any{"worker": "parser-fix", "base_overlay_id": "result-1"})
		}
	}
	for _, status := range []string{"", "unavailable"} {
		data := map[string]any{"worker": "parser-fix", "requested_path": used}
		label := "added"
		if status != "" {
			data["root_status"], label = status, "unreadable"
		}
		out = append(out, folderRefusal{code: policycode.WorkerLaneWorkspaceMismatch, tools: worker, label: label, data: data})
	}
	return out
}

// runFolderRefusals delivers each state to every kind of chat that can meet it.
// The refusal names each path and each piece of work that the host knows.
func runFolderRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	recipients := map[string][]oarproducers.AuthCell{}
	var faults []error
	for _, tool := range []string{"promote_overlay", "task", "instruct_worker"} {
		recipients[tool] = selectWorkerMessageLimitCells(cells, "coordinator", tool)
		if len(recipients[tool]) == 0 {
			faults = append(faults, fmt.Errorf("no coordinator can call %s", tool))
		}
	}
	for _, refusal := range folderRefusals() {
		for _, tool := range refusal.tools {
			for _, cell := range recipients[tool] {
				obs := h.ObserveRejectedTool(ctx, cell, tool, nil, &toolrejection.ToolReject{Code: refusal.code, Data: maps.Clone(refusal.data)})
				label := fmt.Sprintf("folder/%s/%s/%s (%s)", refusal.code, tool, refusal.label, cell.Label)
				if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != refusal.code.String() || obs.HostActions == "" {
					return fmt.Errorf("%s: the refusal lost its text: %+v", label, obs)
				}
				for _, key := range []string{"path", "requested_path", "overlay_id", "base_overlay_id", "worker", "reason"} {
					if value, ok := refusal.data[key].(string); ok && !strings.Contains(obs.Body, value) {
						faults = append(faults, fmt.Errorf("%s: %s %q is not named: %s", label, key, value, obs.Body))
					}
				}
				viols := EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)
				sum.Violations = append(sum.Violations, viols...)
				sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyCellRender(label, obs.HostActions, cell, viols)...)
			}
		}
	}
	return errors.Join(faults...)
}
