package mutation

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func runEdit(inv *invocation) error {
	if operands := inv.operands(); len(operands) > 0 {
		return inv.usage(operands[0], "no operands")
	}
	path, ok := inv.value("--path")
	if !ok || path == "" {
		return inv.usage(inv.name(), "--path PATH")
	}
	oldString, ok := inv.secretSink("--old-string")
	if !ok || oldString == "" {
		return inv.usage(inv.name(), "--old-string TEXT")
	}
	newString, ok := inv.secretSink("--new-string")
	if !ok {
		return inv.usage(inv.name(), "--new-string TEXT")
	}
	if oldString == newString {
		return native.EditArgsConflict("old_string and new_string must differ")
	}
	bound, err := inv.bindStructured(path)
	if err != nil {
		return err
	}
	replaceAll := inv.flag("--replace-all")
	result, err := inv.applyStructuredEdit(
		bound.Resolved.Abs,
		func(resolved projectpaths.Resolved, source string, _ *tools.EditorDocumentText) (string, bool, error) {
			occurrences := strings.Count(source, oldString)
			if occurrences == 0 {
				return "", false, native.EditMiss(inv.ctx, inv.tc, resolved.DisplayPath, resolved.Abs, source, oldString, newString)
			}
			if occurrences > 1 && !replaceAll {
				return "", false, &toolrejection.ToolReject{Code: policycode.EditOldStringAmbiguous, Data: map[string]any{"path": resolved.DisplayPath, "occurrences": occurrences}}
			}
			edited := strings.Replace(source, oldString, newString, 1)
			if replaceAll {
				edited = strings.ReplaceAll(source, oldString, newString)
			}
			return edited, edited != source, nil
		},
	)
	if err != nil {
		return err
	}
	if result.Accepted || result.Saved {
		inv.effects++
	}
	return nil
}

func runReplaceLines(inv *invocation) error {
	if operands := inv.operands(); len(operands) > 0 {
		return inv.usage(operands[0], "no operands")
	}
	path, ok := inv.value("--path")
	if !ok || path == "" {
		return inv.usage(inv.name(), "--path PATH")
	}
	startRaw, ok := inv.value("--start")
	if !ok {
		return inv.usage(inv.name(), "--start LINE")
	}
	endRaw, ok := inv.value("--end")
	if !ok {
		return inv.usage(inv.name(), "--end LINE")
	}
	content, ok := inv.secretSink("--content")
	if !ok {
		return inv.usage(inv.name(), "--content TEXT")
	}
	startLine, err := strconv.Atoi(startRaw)
	if err != nil {
		return inv.usage(startRaw, "1-based start line")
	}
	endLine, err := strconv.Atoi(endRaw)
	if err != nil {
		return inv.usage(endRaw, "1-based end line")
	}
	bound, err := inv.bindStructured(path)
	if err != nil {
		return err
	}
	result, err := inv.applyStructuredEdit(
		bound.Resolved.Abs,
		func(resolved projectpaths.Resolved, source string, _ *tools.EditorDocumentText) (string, bool, error) {
			edited, err := native.ReplaceLineRange(resolved.DisplayPath, source, startLine, endLine, content)
			if err != nil {
				return "", false, err
			}
			return edited, edited != source, nil
		},
	)
	if err != nil {
		return err
	}
	if result.Accepted || result.Saved {
		inv.effects++
	}
	return nil
}

// applyStructuredEdit runs a structured edit and records the pre-effect source
// revision pin from the single basis reading before landing any change.
func (inv *invocation) applyStructuredEdit(
	abs string,
	transform func(resolved projectpaths.Resolved, source string, editor *tools.EditorDocumentText) (string, bool, error),
) (native.WriteResult, error) {
	var hasLastPin bool
	var lastPin toolcontract.ExecutionRevision
	return inv.owners.Operations.Write.ApplyStructuredEdit(
		inv.ctx,
		native.StructuredEditInput{
			Operation: inv.owners.ops[inv.name()],
			Path:      abs,
			Memory:    inv.owners.Revisions.Memory,
			RecordSource: func(pin toolcontract.ExecutionRevision) error {
				if hasLastPin && pin == lastPin {
					return nil
				}
				if err := inv.recordPin(pin); err != nil {
					return err
				}
				lastPin = pin
				hasLastPin = true
				return nil
			},
		},
		inv.tc,
		transform,
	)
}
