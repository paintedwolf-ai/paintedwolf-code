package promptrender

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// folderRefusal is one state of a folder that recorded work belongs to.
type folderRefusal struct {
	code       policycode.Code
	operations []string
	label      string
	data       map[string]any
}

// folderRefusals crosses what the recorded folder is to the chat, the state of
// that folder, the folder the chat uses now, and whether the work is named.
func folderRefusals() []folderRefusal {
	const recorded, used = "/work/web", "/work/copy/web"
	promote := []string{"landings_insert"}
	worker := []string{"workers_insert", "instructions_insert"}
	var out []folderRefusal
	for _, named := range []bool{true, false} {
		for _, kind := range []string{"project_folder", "chat_worktree", "other"} {
			add := func(code policycode.Code, operations []string, status, now string, values map[string]any) {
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
				out = append(out, folderRefusal{code: code, operations: operations, data: data,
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
		out = append(out, folderRefusal{code: policycode.WorkerLaneWorkspaceMismatch, operations: worker, label: label, data: data})
	}
	return out
}

// runFolderRefusals delivers each state to every kind of chat that can meet it.
// The refusal names each path and each piece of work that the host knows.
func runFolderRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	recipients := map[string][]oarproducers.AuthCell{}
	var faults []error
	for _, operation := range []string{"landings_insert", "workers_insert", "instructions_insert"} {
		recipients[operation] = selectRowCells(cells, "coordinator", operation)
		if len(recipients[operation]) == 0 {
			faults = append(faults, fmt.Errorf("no coordinator can make %s", operation))
		}
	}
	for _, refusal := range folderRefusals() {
		for _, operation := range refusal.operations {
			for _, cell := range recipients[operation] {
				obs := h.ObserveRejectedTool(ctx, cell, "command", nil, &toolrejection.ToolReject{Code: refusal.code, Data: maps.Clone(refusal.data)})
				label := fmt.Sprintf("folder/%s/%s/%s (%s)", refusal.code, operation, refusal.label, cell.Label)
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

// workerRepositoryStates are the places where commits can be that a result or a landing does not bring into
// the project: each alone, all together, and with more than a list shows.
func workerRepositoryStates() []map[string]any {
	missing := []map[string]any{{"repository": "library", "commit": "5f1c0a"}}
	var unsaved []map[string]any
	for _, reason := range []privategit.UnsavedReason{privategit.UnsavedOutside, privategit.UnsavedNotFollowed, privategit.UnsavedCached, privategit.UnsavedDetached, privategit.UnsavedUnreadable} {
		unsaved = append(unsaved, map[string]any{"path": "tools/" + string(reason), "reason": string(reason)})
	}
	var out []map[string]any
	for _, landed := range []bool{false, true} {
		kept := []map[string]any{{"path": "tool", "folder": ""}}
		if landed {
			kept = []map[string]any{{"path": "tool", "folder": "/recovery/one/tool.git"}}
		}
		for _, folder := range []string{"", "/workers/one"} {
			state := func(more int, lists map[string]any) {
				data := map[string]any{
					"landed": landed, "folder": folder, "unread": false, "missing": nil, "more_missing": 0, "kept": nil, "more_kept": 0, "unsaved": nil, "more_unsaved": 0,
				}
				for name, list := range lists {
					data[name], data["more_"+name] = list, more
				}
				out = append(out, data)
			}
			state(0, map[string]any{"kept": kept})
			for i := range unsaved {
				state(0, map[string]any{"unsaved": unsaved[i : i+1]})
			}
			all := map[string]any{"kept": kept, "unsaved": unsaved}
			if landed {
				state(0, map[string]any{"missing": missing})
				all["missing"] = missing
			}
			state(0, all)
			state(3, all)
			if !landed {
				state(0, nil)
				out[len(out)-1]["unread"] = true
			}
		}
	}
	return out
}

// unlistedRepositories is state where the list itself cannot be rendered: it has only the numbers.
func unlistedRepositories(state map[string]any) map[string]any {
	out := map[string]any{"landed": state["landed"], "unread": state["unread"]}
	for _, name := range []string{"missing", "kept", "unsaved"} {
		rows, _ := state[name].([]map[string]any)
		more, _ := state["more_"+name].(int)
		out[name] = len(rows) + more
	}
	return out
}
