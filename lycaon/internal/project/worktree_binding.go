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

// rootProjection classifies how one checkout binding applies to one root:
// shared roots belong to another repository or outside space and keep their
// path, moved roots relocate into the checkout, and unavailable roots belong
// to this repository but cannot be projected into the checkout (for example,
// when a nested repository occupies that path in the checkout).
type rootProjection uint8

const (
	rootProjectionShared rootProjection = iota
	rootProjectionMoved
	rootProjectionUnavailable
)

// SubstituteWorktreeRoots relocates the binding's repository roots into its checkout.
// Roots outside the binding's repository stay shared at their original path; roots
// inside the binding's repository that cannot be projected into the checkout are
// omitted rather than left pointing at the main checkout.
func SubstituteWorktreeRoots(roots []projectroot.RootRef, b Binding) []projectroot.RootRef {
	if len(roots) == 0 {
		return roots
	}
	out := make([]projectroot.RootRef, 0, len(roots))
	for _, r := range roots {
		projected, outcome := b.projectRoot(r)
		switch outcome {
		case rootProjectionMoved:
			r.Path = projected
			out = append(out, r)
		case rootProjectionShared:
			out = append(out, r)
		case rootProjectionUnavailable:
			// Omit roots belonging to this repository that cannot be projected
			// into the linked checkout so callers never fall back to the main checkout.
		}
	}
	return out
}

// projectRoot classifies a root against the binding's checkout.
func (b Binding) projectRoot(r projectroot.RootRef) (string, rootProjection) {
	rootPath := r.Path
	if r.Outside || strings.TrimSpace(rootPath) == "" {
		return "", rootProjectionShared
	}
	top := gitrepo.CanonicalDir(b.Toplevel)
	if top == "" {
		return "", rootProjectionShared
	}
	// The top level alone decides, also where the rest of the layout is not known.
	if repo, _ := gitrepo.Discover(rootPath); repo.Root != top {
		return "", rootProjectionShared
	}
	if strings.TrimSpace(b.WorktreePath) == "" {
		return "", rootProjectionUnavailable
	}
	projected, ok := gitrepo.ProjectSubtree(top, b.WorktreePath, rootPath)
	if !ok {
		return "", rootProjectionUnavailable
	}
	return projected, rootProjectionMoved
}
