package tools

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
)

func SocketArgPath(tc ToolContext, raw string) string {
	raw = strings.TrimSpace(raw)
	if abs, err := ApprovalFilePath(tc, raw); err == nil {
		return abs
	}
	return raw
}

// ApprovalFolderVariablePath resolves a path whose leading $name must be a
// folder variable, as in a cwd. ApprovalFilePath takes a $name no folder
// carries for a file name.
func ApprovalFolderVariablePath(tc ToolContext, path string) (string, error) {
	if expanded, matched, err := projectroot.ExpandVariableAddress(tc.Source.Roots, path); matched {
		if err != nil {
			return "", err
		}
		path = expanded
	}
	return ApprovalFilePath(tc, path)
}

// CallerRootDir returns the caller's resolved directory for one attached or
// draft root (including a worker's isolated branch directory), sharing the
// exact same per-caller resolution as ApprovalFilePath and cwd.
func CallerRootDir(tc ToolContext, root projectroot.RootRef) (string, error) {
	if root.Outside || strings.TrimSpace(root.Path) == "" {
		return "", projectroot.ErrUnknownRootLabel
	}
	target := root.Path
	if root.Label != "" {
		target = "@" + root.Label
	}
	abs, err := ApprovalFilePath(tc, target)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func ApprovalFilePath(tc ToolContext, path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	if area, rel, ok := projectroot.SessionAddress(path); ok {
		dir := tc.Host.SessionScratchDir
		unavailable := ErrSessionScratchUnavailable
		if area == projectroot.VirtualOutputLabel {
			dir = tc.Host.SessionOutputDir
			unavailable = ErrSessionOutputUnavailable
		}
		if strings.TrimSpace(dir) == "" {
			return "", unavailable
		}
		return projectroot.SessionPath(dir, rel)
	}

	roots, active := tc.Source.Roots, tc.Source.ActiveRootID
	if branch := strings.TrimSpace(tc.Source.WorkerBranchRoot); branch != "" {
		rel, _, err := projectroot.WorkerBranchRelative(roots, active, path)
		if err != nil {
			return "", err
		}
		path = rel
		roots = []projectroot.RootRef{{ID: projectroot.WorkerBranchRootID, Path: branch, IsPrimary: true}}
		active = projectroot.WorkerBranchRootID
	}
	abs, _, err := projectroot.ResolveAbs(roots, active, path)
	return abs, err
}
