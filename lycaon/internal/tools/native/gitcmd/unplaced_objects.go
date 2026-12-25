package gitcmd

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// showsObjects are the read forms that show the contents of an object an
// operand names.
var showsObjects = map[string]bool{"git show": true, "git cat-file": true, "git diff": true, "git grep": true}

// unplacedObjects returns the storage paths of the objects whose contents the
// command shows without a path that says which file they belong to. A repository
// outside the project is asked about by its folder.
func (p Prepared) unplacedObjects(ctx context.Context) ([]string, error) {
	name := p.command.spec.Name
	if !showsObjects[name] || name == "git cat-file" && !has(p.Argv, "-p") {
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
	operands, kind, head := p.command.beforeDash, "^{blob}", ""
	if name == "git grep" {
		// A tree on its own does not say where its files lie.
		_, operands, _ = grepWords(p.Argv, p.command)
		kind = "^{tree}"
		if head, err = git.ResolveOptionalObject(ctx, root, "HEAD^{tree}"); err != nil {
			return nil, err
		}
	}
	var files []string
	for _, operand := range operands {
		if _, named := revisionPath(operand); named {
			continue
		}
		for selector := range strings.SplitSeq(operand, "..") {
			if selector = strings.TrimPrefix(selector, "."); selector == "" {
				continue
			}
			object, err := git.ResolveOptionalObject(ctx, root, selector)
			if err != nil {
				return nil, err
			}
			if object == "" || object == head {
				continue
			}
			peeled, err := git.ResolveOptionalObject(ctx, root, object+kind)
			if err != nil {
				return nil, err
			}
			if peeled == object {
				files = append(files, gitrepo.StoredObjectFile(root, object))
			}
		}
	}
	return files, nil
}
