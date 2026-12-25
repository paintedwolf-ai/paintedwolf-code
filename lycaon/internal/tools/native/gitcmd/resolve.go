package gitcmd

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Resolve names the catalog Git command an argv invokes: global options
// (-C DIR, -c KEY=VALUE, --no-pager) are skipped and the longest catalogued
// subcommand wins, so git -C DIR stash list is git stash list.
func (o *Owners) Resolve(argv commandprogram.Fields) (string, bool) {
	i := 1
	for i < len(argv) {
		word := argv[i].Value
		switch {
		case word == "-C" || word == "-c":
			i += 2
			continue
		case strings.HasPrefix(word, "-C") || strings.HasPrefix(word, "-c") || word == "--no-pager":
			i++
			continue
		}
		break
	}
	best := ""
	for _, spec := range o.catalog.Commands {
		names := strings.Fields(spec.Name)
		if len(names) < 2 || names[0] != "git" || i+len(names)-1 > len(argv) || len(spec.Name) <= len(best) {
			continue
		}
		match := true
		for k, name := range names[1:] {
			match = match && argv[i+k].Value == name
		}
		if match {
			best = spec.Name
		}
	}
	return best, best != ""
}

// PrepareGit serves the git umbrella command: it resolves the subcommand
// and binds it, or refuses a Git form these owners do not run. nested runs
// git bisect run's check as a child of this request; nil disables run.
func (o *Owners) PrepareGit(ctx context.Context, paths *projectpaths.ProgramPaths, filesystem *mutation.Owners, nested commandprogram.NestedCommand, request commandprogram.OperationRequest) (Prepared, error) {
	name, ok := o.Resolve(request.Argv)
	if _, served := o.specs[name]; !ok || !served {
		if err := ValidateGlobalConfig(request.Argv); err != nil {
			return Prepared{}, err
		}
		return Prepared{}, o.unsupported(name, request)
	}
	request.OperationID = name
	prepared, err := o.Prepare(paths, filesystem, request)
	if err != nil {
		return Prepared{}, err
	}
	prepared.nested = nested
	objects, err := prepared.objectFiles(ctx)
	if err != nil {
		return Prepared{}, err
	}
	for _, file := range slices.Concat(objects...) {
		prepared.Review.PathTargets = append(prepared.Review.PathTargets, commandprogram.PathTarget{Path: file})
	}
	return prepared, nil
}

// objectFiles are the places of each file or folder the command reads by naming
// its Git object instead of a path; an object that lies nowhere is named by the
// file that stores it. A repository outside the project is asked about by its
// folder.
func (p Prepared) objectFiles(ctx context.Context) ([][]string, error) {
	if !readsObjects[p.command.spec.Name] {
		return nil, nil
	}
	bound, err := p.paths.Bind(ctx, p.commandDir(), false)
	if err != nil || bound.Resolved.External {
		return nil, ctx.Err()
	}
	root := gitrepo.FindRoot(bound.Resolved.Abs)
	if root == "" {
		return nil, nil
	}
	var objects [][]string
	operands := p.command.beforeDash
	if p.command.spec.Name == "git ls-tree" {
		operands = operands[:min(1, len(operands))]
	}
	// The type, size and entry names of an object that lies nowhere stay open.
	listsOnly := p.command.spec.Name == "git ls-tree" || p.command.spec.Name == "git cat-file" && !has(p.Argv, "-p")
	for _, operand := range operands {
		if _, named := revisionPath(operand); named {
			continue
		}
		for selector := range strings.SplitSeq(operand, "..") {
			if selector = strings.TrimPrefix(selector, "."); selector == "" {
				continue
			}
			paths, unplaced, err := git.ObjectPaths(ctx, root, selector)
			if err != nil {
				return nil, err
			}
			for i, path := range paths {
				paths[i] = filepath.Join(root, filepath.FromSlash(path))
			}
			if unplaced != "" && !listsOnly {
				paths = []string{gitrepo.StoredObjectFile(root, unplaced)}
			}
			if len(paths) > 0 {
				objects = append(objects, paths)
			}
		}
	}
	return objects, nil
}

// readsObjects are the read forms that show the contents of an object an operand
// names.
var readsObjects = map[string]bool{"git show": true, "git cat-file": true, "git diff": true, "git ls-tree": true, "git grep": true}

// unsupported refuses a Git form with the forms this command language runs.
func (o *Owners) unsupported(name string, request commandprogram.OperationRequest) error {
	word := "git"
	if len(request.Argv) > 1 {
		word = request.Argv[1].Value
	}
	if name != "" {
		word = name
	}
	return &toolrejection.ToolReject{Code: policycode.CommandNativeFormUnsupported, Data: map[string]any{
		"command": "git", "word": word, "expected": "a supported Git form: " + strings.Join(o.Commands(), ", "),
		"source_start_byte": request.Invocation.Span.StartByte, "source_end_byte": request.Invocation.Span.EndByte,
		"source_line": request.Invocation.Span.Line, "source_column": request.Invocation.Span.Column,
	}}
}
