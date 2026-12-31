package gitcmd

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// gitPathTargets follows the already parsed Git subcommand and pathspec
// boundary. Refs, remote names and messages never become file authority.
func gitPathTargets(argv commandprogram.BoundArgv, parsed *command, mode toolcontract.OperationMode, writes bool, paths *projectpaths.ProgramPaths) []commandprogram.PathTarget {
	targets := []commandprogram.PathTarget{}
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
	if len(parsed.dirs) > 0 && writes {
		addOperand(commandprogram.Field{Value: directory}, true)
	}
	operands := argv.Operands()
	afterDash := operands[len(operands)-len(parsed.afterDash):]
	if mode.WritesPathspec {
		for _, path := range afterDash {
			addOperand(path, true)
		}
	}
	if index := mode.WritesOperand; index != nil && len(operands) > *index {
		addOperand(operands[*index], true)
	}
	switch argv.Command {
	case "git apply":
		for _, patch := range operands {
			addOperand(patch, false)
		}
	case "git add", "git clean", "git restore", "git rm", "git mv":
		// Staging, and restoring only the index, leaves the file as it is.
		index := argv.Command == "git add" || argv.Command == "git restore" && has(argv, "-S") && !has(argv, "-W")
		for _, path := range operands {
			addOperand(path, !index && writes)
		}
	case "git commit":
		for _, path := range operands {
			addOperand(path, false)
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
		if len(operands) == 1 {
			path := operands[0]
			path.Value = defaultCloneDirName(path.Value)
			addOperand(path, true)
		}
	case "git reset":
		// Reset with pathspecs unstages in the index and leaves the worktree as it is.
		for _, path := range afterDash {
			addOperand(path, false)
		}
	}
	if _, reads := readForms[argv.Command]; reads {
		for _, path := range namedFiles(argv, parsed, directory) {
			addOperand(commandprogram.Field{Value: path}, false)
		}
	}
	return targets
}
