package detectionpack

import (
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/ptyinput"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CommandTextForTool projects command text for execution and secret matching.
func CommandTextForTool(tool string, args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	if contract, ok := toolcontract.Lookup(strings.TrimSpace(tool)); ok && contract.KeystrokeArg != "" {
		typed, _ := args[contract.KeystrokeArg].(string)
		return strings.Join(ptyinput.DecodeLines(typed), "\n")
	}
	return commandsurface.PrimaryCommandLine(args, nil)
}
