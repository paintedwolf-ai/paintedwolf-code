package toolrejection

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// CommandSurfaceObservation maps parse failures to COMMAND_NOT_ARGV.
// Recovery follows the invocation mode.
func CommandSurfaceObservation(
	toolName, profileID, displayCommand string,
	args map[string]any,
	err error,
) *ToolReject {
	if err == nil || !commandsurface.IsCommandSurfaceError(err) {
		return nil
	}
	contract, ok := toolcontract.Lookup(toolName)
	if !ok || !toolcontract.IsClass(toolName, toolcontract.ClassCommandSurface) {
		return nil
	}
	// Literal-argv command-surface errors (COMMAND_NOT_ARGV) only arise on
	// command surfaces that run a single-process terminal (terminal_capture or
	// held terminal view). Program-only command surfaces such as verify parse
	// through ParseAdmitted / ProgramSyntaxObservation instead.
	supportsTerminalCapture := contract.Supports(toolcontract.CapabilityTerminalCapture)
	if !supportsTerminalCapture && !toolcontract.IsClass(toolName, toolcontract.ClassHeldTerminalView) {
		return nil
	}
	rawCommand, _ := args["command"].(string)
	vars := commandsurface.CommandRejectVars(profileID, displayCommand, rawCommand, err)
	_, capture := args["terminal_capture"].(map[string]any)
	hasTerminalCapture := supportsTerminalCapture && capture
	vars["terminal_capture"] = hasTerminalCapture
	if hasTerminalCapture && errors.Is(err, commandsurface.ErrSequenceUnsupported) {
		vars["reason"] = "terminal_capture runs one program; `|`, `&&`, `||`, and `;` run several without terminal_capture"
	}
	return RejectInvalidArguments(policycode.CommandNotArgv, vars)
}

// ScopeObservation maps coordinator sandbox scope failures to observation tokens.
func ScopeObservation(profileID, turnSurfaceID, toolName, path string, err error) *ToolReject {
	if err == nil || profileID != toolcontract.CoordinatorProfileID {
		return nil
	}
	var scopeErr *sandbox.ScopeError
	if !errors.As(err, &scopeErr) {
		return nil
	}
	code := coordinatorScopeRejectCode(toolName, turnSurfaceID, scopeErr.Kind)
	if code.IsZero() {
		return nil
	}
	if path == "" {
		path = scopeErr.Path
	}
	data := map[string]any{
		"tool": toolName,
		"path": path,
	}
	if code == policycode.CoordinatorReadOutsideScope {
		data["patterns_list"] = PatternsList(scopeErr.Allowed)
		if scopeErr.RecoveryData {
			data["reason"] = "recovery_data"
		}
	}
	if code == policycode.CoordinatorInvestigateDeniedPath {
		for k, v := range coordinatorInvestigateDenyData(path) {
			data[k] = v
		}
	}
	return &ToolReject{Code: code, Data: data}
}

// PatternsList writes path patterns as the list a refusal shows.
func PatternsList(patterns []string) string {
	var b strings.Builder
	for _, pattern := range patterns {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			fmt.Fprintf(&b, "- `%s`\n", pattern)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func coordinatorScopeRejectCode(toolName, turnSurfaceID string, kind sandbox.ScopeKind) policycode.Code {
	switch kind {
	case sandbox.ScopeWrite:
		if !toolcontract.MutatesContent(toolName) {
			return policycode.Code{}
		}
		if turnSurfaceID == toolcontract.SurfaceImplementInvestigate {
			return policycode.CoordinatorInvestigateDeniedPath
		}
		return policycode.Code{}
	case sandbox.ScopeRead:
		return policycode.CoordinatorReadOutsideScope
	}
	return policycode.Code{}
}

func coordinatorInvestigateDenyData(path string) map[string]any {
	path = filepath.ToSlash(strings.TrimSpace(path))
	switch {
	case pathglob.Match(".git/**", path):
		return map[string]any{
			"escape":     "Use command for git commands",
			"path_class": "vcs",
		}
	case pathglob.Match("node_modules/**", path), pathglob.Match("vendor/**", path):
		return map[string]any{
			"escape":     "Run the package manager via command",
			"path_class": "dependencies",
		}
	default:
		return map[string]any{
			"escape":     "Use the tool that owns this path class",
			"path_class": "other",
		}
	}
}

func PathFromToolArgs(args map[string]any) string {
	if p, ok := args["path"].(string); ok && p != "" {
		return p
	}
	return ""
}
