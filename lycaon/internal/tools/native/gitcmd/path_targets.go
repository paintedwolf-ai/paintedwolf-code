package gitcmd

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// gitPathTargets follows the already parsed Git subcommand and pathspec
// boundary. Refs, remote names and messages never become file authority.
func gitPathTargets(argv commandprogram.BoundArgv, parsed *command, mode toolcontract.OperationMode, cwd string) []commandprogram.PathTarget {
	targets := []commandprogram.PathTarget{}
	_, mutating := mutateForms[argv.Command]
	mutating = mutating && !mode.ReadOnly
	target := func(path string, write, folder bool) {
		if path != "" && path != "-" {
			targets = append(targets, commandprogram.PathTarget{Path: path, Write: write, Folder: folder})
		}
	}
	directory := cwd
	for _, next := range parsed.dirs {
		if filepath.IsAbs(next) {
			directory = filepath.Clean(next)
		} else {
			directory = filepath.Join(directory, next)
		}
		target(directory, false, true)
	}
	if len(parsed.dirs) > 0 && mutating {
		target(directory, true, true)
	}
	from := func(path string) string {
		if path != "" && path != "-" && !filepath.IsAbs(path) {
			return filepath.Join(directory, path)
		}
		return path
	}
	addOperand := func(path string, write bool) { target(from(path), write, false) }
	addFolder := func(path string, write bool) { target(from(path), write, true) }
	operands := argv.Operands().Values()
	if mode.WritesPathspec {
		for _, path := range parsed.afterDash {
			addOperand(path, true)
		}
	}
	if index := mode.WritesOperand; index != nil && len(operands) > *index {
		addFolder(operands[*index], true)
	}
	switch argv.Command {
	case "git add", "git clean", "git restore":
		for _, path := range operands {
			addOperand(path, argv.Command != "git add")
		}
	case "git init":
		if len(operands) == 1 {
			addFolder(operands[0], true)
		}
	case "git clone":
		if len(operands) > 0 {
			if source, local := gitargv.LocalCloneSourcePath(operands[0]); local {
				addOperand(source, false)
			}
		}
		if len(operands) > 1 {
			addFolder(operands[1], true)
		} else if len(operands) == 1 {
			addFolder(defaultCloneDirName(operands[0]), true)
		}
	case "git reset":
		for _, path := range parsed.afterDash {
			addOperand(path, true)
		}
	case "git diff", "git status", "git ls-files":
		for _, path := range parsed.afterDash {
			addOperand(path, false)
		}
	}
	return targets
}
