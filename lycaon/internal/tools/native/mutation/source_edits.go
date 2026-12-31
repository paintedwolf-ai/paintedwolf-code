package mutation

import (
	"strconv"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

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
