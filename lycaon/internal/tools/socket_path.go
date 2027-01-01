package tools

import (
	"os"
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

// RequestedPath gives the absolute place an entry of a capability request
// names. A relative entry starts at the call's folder cwd, @label and $name at
// the folder they name, and ~ or $HOME at the person's home. It judges no access: the
// place may lie outside every folder of the call. It reports false when the
// call has no folder to start from, or a leading $name or
// session folder stands for none.
func RequestedPath(tc ToolContext, cwd, entry string) (string, bool) {
	if filepath.IsAbs(entry) {
		return entry, true
	}
	rest, home := strings.CutPrefix(entry, "~")
	home = home && (rest == "" || rest[0] == '/')
	if name, below, variable := projectroot.ParseVariablePrefix(entry); variable && name == "HOME" {
		rest, home = below, true
	}
	if home {
		dir, err := os.UserHomeDir()
		return filepath.Join(dir, rest), err == nil
	}
	address, named, err := projectroot.ExpandVariableAddress(tc.Source.Roots, entry)
	if err != nil || !named && projectroot.StartsWithExpansion(entry) {
		return "", false
	}
	if filepath.IsAbs(address) {
		return address, true
	}
	if strings.HasPrefix(address, "@") {
		folder, rest, _ := strings.Cut(address, "/")
		if dir, err := ApprovalFilePath(tc, folder); err == nil {
			return filepath.Join(dir, rest), true
		}
		if _, _, session := projectroot.SessionAddress(folder); named || session {
			return "", false
		}
	}
	folder, ok := callFolder(tc, cwd)
	return filepath.Join(folder, entry), ok
}

// callFolder is where a call that names cwd starts: the active folder when it
// names none, and the chat's scratch folder in a chat without folders.
func callFolder(tc ToolContext, cwd string) (string, bool) {
	if cwd = strings.TrimSpace(cwd); cwd == "" {
		cwd = "."
		if len(tc.Source.Roots) == 0 && strings.TrimSpace(tc.Source.WorkerBranchRoot) == "" {
			cwd = "@" + projectroot.VirtualScratchLabel
		}
	}
	dir, err := ApprovalFolderVariablePath(tc, cwd)
	return dir, err == nil
}
