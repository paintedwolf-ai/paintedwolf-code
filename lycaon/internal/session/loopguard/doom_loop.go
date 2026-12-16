package loopguard

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// DoomLoopMaxAttempts is the max model responses repeating identical tool+args
// before blocking.
const DoomLoopMaxAttempts = 8

// DoomLoopMaxSameCodeRejects bounds consecutive rejected responses with identical arguments.
const DoomLoopMaxSameCodeRejects = 2

// DoomLoopMaxCodeRepeats bounds a tool's rejected responses for one code.
const DoomLoopMaxCodeRepeats = 3

// DoomLoopGuard supplies repetition checks and observations for OAR.
type DoomLoopGuard interface {
	promptloop.DoomLoopGuard
	CodeRejectResponses(sessionID, tool, code string) int
	FruitlessSearchRun(sessionID, tool string, args map[string]any) int
	SetPageTargetResolver(func(sessionID, pageID string) string)
	SetReviewIntentResolver(func(context.Context, string) (string, error))
	SetProgressPrerequisiteResolver(func(context.Context, string) (progress.PrerequisiteState, error))
}

// doomLoopQuestionArgs identifies a search question independently of scope and pagination.
var doomLoopQuestionArgs = map[string][]string{
	toolcontract.ToolGrep: {"pattern", "case_insensitive", "structural", "lang"},
	toolcontract.ToolFind: {"name_glob", "pattern", "type"},
	// recall splits the same way: query is the question, widen and limit scope it.
	toolcontract.ToolRecall: {"query"},
}

// doomLoopQuestionKey excludes scope and pagination from tracked search identity.
func doomLoopQuestionKey(tool string, args map[string]any) (string, bool) {
	name := strings.ToLower(strings.TrimSpace(tool))
	keys, ok := doomLoopQuestionArgs[name]
	if !ok {
		return "", false
	}
	question := make(map[string]any, len(keys))
	for _, key := range keys {
		if v, present := args[key]; present {
			question[key] = v
		}
	}
	if len(question) == 0 {
		return "", false
	}
	b, err := json.Marshal(question)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(append([]byte(name), b...))
	return fmt.Sprintf("%x", sum[:8]), true
}

// doomLoopFingerprintArgs excludes display copy and idle waits from invocation identity.
func doomLoopFingerprintArgs(tool string, args map[string]any) map[string]any {
	name := strings.ToLower(strings.TrimSpace(tool))
	switch name {
	case toolcontract.ToolSummarize:
		if args == nil {
			return map[string]any{}
		}
		out := make(map[string]any, 4)
		for _, key := range []string{"path", "paths", "content", "pattern"} {
			if v, ok := args[key]; ok {
				out[key] = v
			}
		}
		return out
	case toolcontract.ToolCapturePage, toolcontract.ToolMeasurePage, toolcontract.ToolPageAct, toolcontract.ToolPageSnapshot:
		return doomLoopVisualDriveArgs(args)
	case toolcontract.ToolRenderView:
		return doomLoopRenderViewArgs(args)
	case toolcontract.ToolUpdateProgress:
		return doomLoopUpdateProgressArgs(args)
	case toolcontract.ToolPython:
		if args == nil {
			return map[string]any{}
		}
		if _, hasPurpose := args["purpose"]; !hasPurpose {
			return args
		}
		out := make(map[string]any, len(args)-1)
		for k, v := range args {
			if k != "purpose" {
				out[k] = v
			}
		}
		return out
	default:
		return args
	}
}

// doomLoopUpdateProgressArgs normalizes terminal label edits while keeping row IDs and handles distinct.
func doomLoopUpdateProgressArgs(args map[string]any) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	m, err := progress.PrepareMutation(args)
	if err != nil {
		return args
	}
	if mutationAllTerminal(m) {
		fingerprint := map[string]any{"all_terminal": true}
		if len(m.AcknowledgeResults) > 0 {
			fingerprint["acknowledge_results"] = m.AcknowledgeResults
		}
		return fingerprint
	}
	return args
}

func mutationAllTerminal(m progress.Mutation) bool {
	if len(m.Add) > 0 || len(m.Remove) > 0 {
		return false
	}
	if len(m.Replace) > 0 {
		for _, r := range m.Replace {
			if r.State == "" || r.State == progress.ProgressStatePending {
				return false
			}
		}
		return true
	}
	if len(m.Update) > 0 {
		for _, u := range m.Update {
			if u.State == nil || *u.State == progress.ProgressStatePending {
				return false
			}
		}
		return true
	}
	return false
}

// doomLoopPageTargetArg groups reopened pages by target, using ids for unresolved handles.
func doomLoopPageTargetArg(tool string, args map[string]any, resolve func(string) string) (string, bool) {
	if family, ok := toolcontract.FamilyOf(strings.ToLower(strings.TrimSpace(tool))); !ok || family != toolcontract.FamilyPage {
		return "", false
	}
	pageID, _ := args["id"].(string)
	pageID = strings.TrimSpace(pageID)
	if pageID == "" {
		return "", false
	}
	if resolve != nil {
		if target := strings.TrimSpace(resolve(pageID)); target != "" {
			return target, true
		}
	}
	return pageID, true
}

// doomLoopVisualDriveArgs retains the target and material actions, excluding captions and waits.
func doomLoopVisualDriveArgs(args map[string]any) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	out := make(map[string]any, 6)
	for _, key := range []string{"url", "project_dir", "selector", "viewport", "selectors"} {
		if v, ok := args[key]; ok {
			out[key] = v
		}
	}
	if actions, ok := args["actions"]; ok {
		if material := doomLoopMaterialActions(actions); material != nil {
			out["actions"] = material
		}
	}
	return out
}

func doomLoopRenderViewArgs(args map[string]any) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	out := make(map[string]any, 4)
	for _, key := range []string{"markup", "html", "svg", "viewport"} {
		if v, ok := args[key]; ok {
			out[key] = v
		}
	}
	return out
}

func doomLoopMaterialActions(raw any) any {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return raw
	}
	for _, step := range list {
		m, ok := step.(map[string]any)
		if !ok {
			return raw
		}
		typ, _ := m["type"].(string)
		if !strings.EqualFold(strings.TrimSpace(typ), "wait") {
			return raw
		}
	}
	// Pure wait scripts are equivalent to a bare snapshot of the same target.
	return nil
}
