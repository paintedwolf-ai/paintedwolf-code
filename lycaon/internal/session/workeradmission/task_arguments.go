package workeradmission

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func parseTaskCharter(args map[string]any) (api.WorkerTaskCharter, error) {
	raw, ok := args["brief"].(map[string]any)
	if !ok {
		return api.WorkerTaskCharter{}, InvalidTaskArgument("brief", "missing_brief")
	}
	goal, err := requiredTaskCharterString(raw, "goal")
	if err != nil {
		return api.WorkerTaskCharter{}, err
	}
	doneWhen, err := taskCharterStrings(raw, "done_when", true)
	if err != nil {
		return api.WorkerTaskCharter{}, err
	}
	knownFacts, err := taskCharterStrings(raw, "known_facts", false)
	if err != nil {
		return api.WorkerTaskCharter{}, err
	}
	constraints, err := taskCharterStrings(raw, "constraints", false)
	if err != nil {
		return api.WorkerTaskCharter{}, err
	}
	contextRefs, err := taskCharterStrings(raw, "context_refs", false)
	if err != nil {
		return api.WorkerTaskCharter{}, err
	}
	charter := api.WorkerTaskCharter{
		Goal: goal, KnownFacts: knownFacts, Constraints: constraints,
		DoneWhen: doneWhen, ContextRefs: contextRefs,
	}
	if field, count, over := spawn.CharterListTooLong(charter); over {
		return api.WorkerTaskCharter{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{
				"field": "brief." + field, "reason": "brief_list_too_long",
				"count": count, "max_items": spawn.MaxTaskCharterItems,
			},
		}
	}
	if n := spawn.TaskCharterRunes(charter); n > spawn.MaxTaskCharterRunes {
		return api.WorkerTaskCharter{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{
				"field": "brief", "reason": "brief_too_long",
				"brief_characters": n, "brief_limit": spawn.MaxTaskCharterRunes,
			},
		}
	}
	if value, exists := args["shared_context"]; exists {
		text, ok := value.(string)
		if !ok || utf8.RuneCountInString(text) > spawn.MaxSharedContextRunes {
			return api.WorkerTaskCharter{}, InvalidTaskArgument("shared_context", "expected_text_up_to_8192_characters")
		}
		charter.SharedContext = strings.TrimSpace(guidance.StripHostBlocks(text))
	}
	return charter, nil
}

func requiredTaskCharterString(raw map[string]any, field string) (string, error) {
	rawValue, exists := raw[field]
	if !exists || rawValue == nil {
		return "", InvalidTaskArgument("brief."+field, "required_string")
	}
	value, ok := rawValue.(string)
	if !ok {
		return "", InvalidTaskArgument("brief."+field, "invalid_string")
	}
	value = strings.TrimSpace(guidance.StripHostBlocks(strings.TrimSpace(value)))
	if value == "" {
		return "", InvalidTaskArgument("brief."+field, "required_string")
	}
	return value, nil
}

func taskCharterStrings(raw map[string]any, field string, required bool) ([]string, error) {
	value, exists := raw[field]
	if !exists || value == nil {
		if required {
			return nil, InvalidTaskArgument("brief."+field, "required_string_array")
		}
		return nil, nil
	}
	var items []string
	switch values := value.(type) {
	case []any:
		items = make([]string, 0, len(values))
		for _, item := range values {
			text, ok := item.(string)
			if !ok {
				return nil, InvalidTaskArgument("brief."+field, "invalid_string_array")
			}
			items = append(items, text)
		}
	case []string:
		items = append([]string(nil), values...)
	default:
		return nil, InvalidTaskArgument("brief."+field, "invalid_string_array")
	}
	for i := range items {
		items[i] = strings.TrimSpace(guidance.StripHostBlocks(strings.TrimSpace(items[i])))
		if items[i] == "" {
			return nil, InvalidTaskArgument("brief."+field, "empty_array_item")
		}
	}
	if required && len(items) == 0 {
		return nil, InvalidTaskArgument("brief."+field, "required_string_array")
	}
	return items, nil
}

// InvalidTaskArgument identifies a refused field of the task call.
func InvalidTaskArgument(field, reason string) error {
	return &toolrejection.ToolReject{
		Code: policycode.ToolArgsInvalid,
		Data: map[string]any{"field": field, "reason": reason},
	}
}

func plannedTaskCharter(planned *api.WorkerTaskCharter, args map[string]any) (api.WorkerTaskCharter, error) {
	if planned == nil {
		return parseTaskCharter(args)
	}
	charter := *planned
	if field, count, over := spawn.CharterListTooLong(charter); over {
		return charter, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{
				"field": "brief." + field, "reason": "brief_list_too_long",
				"count": count, "max_items": spawn.MaxTaskCharterItems,
			},
		}
	}
	if strings.TrimSpace(charter.Goal) == "" || len(charter.DoneWhen) == 0 || spawn.TaskCharterRunes(charter) > spawn.MaxTaskCharterRunes {
		return charter, InvalidTaskArgument("workflow_work_id", "invalid_planned_charter")
	}
	if _, given := args["brief"]; given {
		supplemental, err := parseTaskCharter(args)
		if err != nil {
			return charter, err
		}
		charter.Supplement = &supplemental
	} else if value, exists := args["shared_context"]; exists {
		text, ok := value.(string)
		if !ok || utf8.RuneCountInString(text) > spawn.MaxSharedContextRunes {
			return charter, InvalidTaskArgument("shared_context", "expected_text_up_to_8192_characters")
		}
		charter.SharedContext += "\n\n" + guidance.StripHostBlocks(text)
	}
	combined := utf8.RuneCountInString(charter.SharedContext)
	if charter.Supplement != nil {
		combined += utf8.RuneCountInString(charter.Supplement.SharedContext)
	}
	if combined > 2*spawn.MaxSharedContextRunes {
		return charter, InvalidTaskArgument("shared_context", "combined_context_too_long")
	}
	return charter, nil
}

// Only an omitted file list inherits the files of a plan.
func parseTaskFilesArg(args map[string]any) ([]string, error) {
	raw, given := args["files"]
	if !given {
		return nil, nil
	}
	files, err := workerrecords.TextList(raw)
	if err != nil {
		var invalid *workerrecords.TextListError
		if !errors.As(err, &invalid) {
			return nil, err
		}
		if invalid.Index >= 0 {
			return nil, InvalidTaskArgument(fmt.Sprintf("files[%d]", invalid.Index), "expected_nonempty_text")
		}
	}
	if files == nil {
		return nil, InvalidTaskArgument("files", "expected_array")
	}
	return files, nil
}

func workerNameArg(args map[string]any) (string, error) {
	raw, ok := args["name"]
	if !ok || raw == nil {
		return "", nil
	}
	name, ok := raw.(string)
	name = strings.TrimSpace(name)
	if !ok || name == "" || len([]rune(name)) > 64 {
		return "", &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": "name", "reason": "invalid_worker_name"}}
	}
	return name, nil
}

// MaxWorkerPrerequisites bounds the worker names in a task's dependency list.
const MaxWorkerPrerequisites = 32

func parseAfterWorkers(args map[string]any) ([]string, error) {
	raw, given := args["after_workers"]
	if !given {
		return nil, nil
	}
	names, err := workerrecords.TextList(raw)
	var invalid *workerrecords.TextListError
	if errors.As(err, &invalid) && invalid.Index >= 0 {
		return nil, InvalidTaskArgument("after_workers", "empty_or_repeated_worker_name")
	}
	if err != nil || names == nil {
		return nil, InvalidTaskArgument("after_workers", "expected_worker_names")
	}
	if len(names) > MaxWorkerPrerequisites {
		return nil, InvalidTaskArgument("after_workers", "too_many_prerequisites")
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			return nil, InvalidTaskArgument("after_workers", "empty_or_repeated_worker_name")
		}
		seen[name] = true
	}
	return names, nil
}
