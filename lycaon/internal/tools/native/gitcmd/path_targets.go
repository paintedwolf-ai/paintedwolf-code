package gitcmd

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// gitPathTargets follows the already parsed Git subcommand and pathspec
// boundary. Refs, remote names and messages never become file authority.
func gitPathTargets(argv commandprogram.BoundArgv, parsed *command, mode string, paths *projectpaths.ProgramPaths) []commandprogram.PathTarget {
	targets := []commandprogram.PathTarget{}
	_, mutating := mutateForms[argv.Command]
	if argv.Command == "git clean" && mode == "dry-run" || argv.Command == "git stash" && mode == "show" {
		mutating = false
	}
	// Keep the original field through -C normalization so a reserved
	// name cannot become an ordinary absolute path beneath the checkout.
	directory := paths.Cwd().Abs
	addOperand := func(field commandprogram.Field, write bool) {
		target := projectpaths.PhysicalTarget(field, write)
		if !target.Unresolved && !projectpaths.DeviceOperand(field, write) {
			return
		}
		// A database address keeps its own spelling so its refusal names
		// the entry, not a path beneath the checkout.
		if projectpaths.DatabaseAddress(paths, field.Value) {
			target.Unresolved = true
		} else if !filepath.IsAbs(field.Value) {
			target.Path = filepath.Join(directory, field.Value)
		}
		targets = append(targets, target)
	}
	for _, next := range parsed.dirs {
		addOperand(next, false)
		if filepath.IsAbs(next.Value) {
			directory = filepath.Clean(next.Value)
		} else {
			directory = filepath.Join(directory, next.Value)
		}
	}
	if len(parsed.dirs) > 0 && mutating {
		addOperand(commandprogram.Field{Value: directory}, true)
	}
	operands := argv.Operands()
	afterDash := operands[len(operands)-len(parsed.afterDash):]
	switch argv.Command {
	case "git clean", "git restore", "git rm", "git mv":
		for _, path := range operands {
			addOperand(path, true)
		}
	case "git checkout":
		if mode == "paths" {
			for _, path := range afterDash {
				addOperand(path, true)
			}
		}
	case "git worktree":
		if len(operands) > 1 && (operands[0].Value == "add" || operands[0].Value == "remove") {
			addOperand(operands[1], true)
		}
	case "git init":
		if len(operands) == 1 {
			addOperand(operands[0], true)
		}
	case "git clone":
		if len(operands) > 0 {
			if source, local := gitargv.LocalCloneSourcePath(operands[0].Value); local {
				path := operands[0]
				path.Value = source
				addOperand(path, false)
			}
		}
		if len(operands) > 1 {
			addOperand(operands[1], true)
		} else if len(operands) == 1 {
			path := operands[0]
			path.Value = defaultCloneDirName(path.Value)
			addOperand(path, true)
		}
	case "git reset":
		for _, path := range afterDash {
			addOperand(path, true)
		}
	case "git add", "git commit", "git apply", "git status", "git ls-files":
		for _, path := range operands {
			addOperand(path, false)
		}
	case "git blame":
		addOperand(operands[len(operands)-1], false)
	case "git grep":
		// Without -e the first operand is still data, even after --.
		if !has(argv, "-e") && len(parsed.beforeDash) == 0 && len(afterDash) > 0 {
			afterDash = afterDash[1:]
		}
		fallthrough
	case "git diff":
		for _, path := range afterDash {
			addOperand(path, false)
		}
	}
	return targets
}
