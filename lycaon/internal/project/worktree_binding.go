package project

import (
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// Binding is one checkout projection over one repository, as the path resolver
// needs to see it.
type Binding struct {
	ID           string
	Toplevel     string // the repository's canonical toplevel
	WorktreePath string // the target checkout
	Branch       string
	BaseBranch   string
}

// SubstituteWorktreeRoots relocates the binding's repository roots into its checkout.
// It returns every input root, in order and with its identity; a root the binding does not
// project keeps its path.
func SubstituteWorktreeRoots(roots []projectroot.RootRef, b Binding) []projectroot.RootRef {
	if len(roots) == 0 {
		return roots
	}
	out := make([]projectroot.RootRef, len(roots))
	for i, r := range roots {
		if projected, ok := b.projectRoot(r); ok {
			r.Path = projected
		}
		out[i] = r
	}
	return out
}

// projectRoot returns a root's place in the binding's checkout. It refuses the outside
// namespace, a root whose containing repository is not the binding's, and a projection that
// crosses a nested repository boundary in the checkout.
func (b Binding) projectRoot(r projectroot.RootRef) (string, bool) {
	rootPath := r.Path
	if r.Outside || strings.TrimSpace(b.WorktreePath) == "" || strings.TrimSpace(rootPath) == "" {
		return "", false
	}
	top := gitrepo.CanonicalDir(b.Toplevel)
	if top == "" {
		return "", false
	}
	// The top level alone decides, also where the rest of the layout is not known.
	if repo, _ := gitrepo.Discover(rootPath); repo.Root != top {
		return "", false
	}
	return gitrepo.ProjectSubtree(top, b.WorktreePath, rootPath)
}
