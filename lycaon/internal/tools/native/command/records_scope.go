package command

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// RecordsCommandScopeAdmits decides whether a command_scope: records authority
// frame admits the resolved command without inspecting raw command text.
// Admitted forms:
//   - managed sqlite3 (never device files)
//   - cat, head, and sed -n exclusively on operands under @skills/
func RecordsCommandScopeAdmits(specName string, native bool, deviceDatabase bool, argv []string) bool {
	if !native {
		return false
	}
	switch specName {
	case "sqlite3":
		return !deviceDatabase
	case "cat", "head":
		return allSkillsOperands(argv[1:], false)
	case "sed":
		return allSkillsOperands(argv[1:], true)
	default:
		return false
	}
}

func allSkillsOperands(args []string, requireQuiet bool) bool {
	sawQuiet := !requireQuiet
	sawOperand := false
	endFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endFlags && arg == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(arg, "-") && arg != "-" {
			if requireQuiet {
				if arg == "-n" || arg == "--quiet" || arg == "--silent" {
					sawQuiet = true
					continue
				}
				if arg == "-e" {
					i++ // skip script argument
					continue
				}
				// Disallow in-place edits or arbitrary flags under records scope.
				return false
			}
			// Allow simple -n <lines> for head.
			if arg == "-n" {
				i++
				continue
			}
			if strings.HasPrefix(arg, "-n") {
				continue
			}
			return false
		}
		// For sed -n, the first non-flag argument without -e is the address script (e.g. '1,20p').
		if requireQuiet && !sawOperand && !strings.HasPrefix(arg, "@skills/") {
			sawOperand = true
			continue
		}
		if !strings.HasPrefix(arg, "@skills/") || strings.Contains(arg, "..") {
			return false
		}
		sawOperand = true
	}
	return sawQuiet && sawOperand
}

func (d *ProgramDispatcher) checkRecordsCommandScope(ctx context.Context, spec toolcontract.CommandSpecification, native bool, request commandprogram.OperationRequest) error {
	if d.run == nil || d.run.executor == nil || d.run.executor.Metadata == nil {
		return nil
	}
	reach, ok := d.run.executor.Metadata.RecordsReach(ctx, d.run.tc.Identity.SessionID, d.run.tc.ProfileID(), nil, nil, recordrelations.Topology{})
	if !ok || reach.CommandScope != recordrelations.CommandScopeRecords {
		return nil
	}
	deviceDB := native && spec.Name == "sqlite3" && d.DeviceOperand(spec, request.Argv)
	if RecordsCommandScopeAdmits(spec.Name, native, deviceDB, request.Argv.Values()) {
		return nil
	}
	return &toolrejection.ToolReject{
		Code: "COMMAND_RECORDS_NOT_AVAILABLE",
		Data: map[string]any{
			"command":        spec.Name,
			"records_kind":   string(recordrelations.RootKind),
			"records_reader": reach.ReaderRole(),
		},
		NoFallback: true,
	}
}
