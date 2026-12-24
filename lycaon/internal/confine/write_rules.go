package confine

import (
	"cmp"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// WriteRules is what the project's rules answer about writes by a program the
// host only starts. Like ViewBoundary it is a current host fact, not reviewed
// authority: it only narrows a launch.
type WriteRules struct {
	// Folders names the rule that refuses every write; the attached folders are
	// then read-only.
	Folders string
	// Refused are file patterns, as pathglob.NamesFile reads them, that no
	// approval opens.
	Refused []string
	// Reviewed are file patterns whose files open one by one, each through the
	// review of its refused write.
	Reviewed []string
	// Asked names the rule that asks before a launch that may write. It holds a
	// launch nobody was asked about.
	Asked string
}

// Merge adds what other refuses.
func (w WriteRules) Merge(other WriteRules) WriteRules {
	out := w.clone()
	out.Folders, out.Asked = cmp.Or(w.Folders, other.Folders), cmp.Or(w.Asked, other.Asked)
	for _, pattern := range other.Refused {
		if !slices.Contains(out.Refused, pattern) {
			out.Refused = append(out.Refused, pattern)
		}
	}
	for _, pattern := range other.Reviewed {
		if !slices.Contains(out.Reviewed, pattern) {
			out.Reviewed = append(out.Reviewed, pattern)
		}
	}
	return out
}

// Unasked is what holds a launch that got no question of its own: a rule that
// would have asked refuses its writes.
func (w WriteRules) Unasked() WriteRules {
	out := w.clone()
	out.Folders, out.Asked = cmp.Or(w.Folders, w.Asked), ""
	return out
}

// Unenforceable returns the rule that only a boundary can hold when this
// request runs without one, and empty otherwise.
func (r Request) Unenforceable() string {
	if r.WriteRules.Empty() || len(r.Roots) == 0 || !r.HostExecution && confinementRequired() && Available() {
		return ""
	}
	patterns := append(slices.Clone(r.WriteRules.Refused), r.WriteRules.Reviewed...)
	if r.WriteRules.Folders != "" {
		return r.WriteRules.Folders
	}
	return patterns[0]
}

// Empty reports that no rule narrows the launch. A rule that asks has been
// answered by the time it starts.
func (w WriteRules) Empty() bool {
	return w.Folders == "" && len(w.Refused) == 0 && len(w.Reviewed) == 0
}

// FileRule returns the rule that holds path in an attached folder and whether
// a review may open it. A path no file rule names has no layer.
func (w WriteRules) FileRule(path string, roots []string) (FloorLayer, string) {
	specs := slices.DeleteFunc(writeRuleSpecs(Confinement{Roots: roots, WriteRules: w}), func(spec HardDenyWriteSpec) bool {
		return spec.Folder
	})
	var rules FilesystemRules
	rules.add(denySpecRule(specs, FloorRuleReviewed))
	rules.add(denySpecRule(specs, FloorRuleRefused))
	if err := rules.compilePatterns(); err != nil {
		return "", ""
	}
	verdict := rules.Verdict(AccessWrite, path)
	if verdict.Allowed || verdict.Rule == "" {
		return "", ""
	}
	return verdict.Layer, verdict.Rule
}

// Admits reports whether a process started under w may keep running under
// next: it can change nothing that next refuses.
func (w WriteRules) Admits(next WriteRules) bool {
	if w.Folders != "" {
		return true
	}
	if next.Asked != "" && w.Asked == "" {
		return false
	}
	covered := func(pattern string) bool {
		return slices.Contains(w.Refused, pattern) || slices.Contains(w.Reviewed, pattern)
	}
	return next.Folders == "" &&
		!slices.ContainsFunc(next.Refused, func(pattern string) bool { return !slices.Contains(w.Refused, pattern) }) &&
		!slices.ContainsFunc(next.Reviewed, func(pattern string) bool { return !covered(pattern) })
}

func (w WriteRules) clone() WriteRules {
	return WriteRules{Folders: w.Folders, Asked: w.Asked, Refused: slices.Clone(w.Refused), Reviewed: slices.Clone(w.Reviewed)}
}

// writeRuleSpecs states the rules below each attached folder. The host's own
// work folders stay writable. Git keeps its private files unless a pattern
// names them.
func writeRuleSpecs(c Confinement) []HardDenyWriteSpec {
	if c.WriteRules.Empty() {
		return nil
	}
	work := c.privateWorkRoots()
	var out []HardDenyWriteSpec
	for _, raw := range c.Roots {
		root := fspath.CanonicalPath(strings.TrimSpace(raw))
		if root == "" {
			continue
		}
		if c.WriteRules.Folders != "" {
			out = append(out, HardDenyWriteSpec{Layer: FloorRuleRefused, Subpath: root, ExceptSubpaths: work, Rule: c.WriteRules.Folders})
			continue
		}
		for _, pattern := range c.WriteRules.Refused {
			out = append(out, fileRuleSpecs(FloorRuleRefused, pattern, root, work)...)
		}
		for _, pattern := range c.WriteRules.Reviewed {
			out = append(out, fileRuleSpecs(FloorRuleReviewed, pattern, root, work)...)
		}
	}
	return out
}

func fileRuleSpecs(layer FloorLayer, pattern, root string, work []string) []HardDenyWriteSpec {
	whole := HardDenyWriteSpec{Layer: layer, Subpath: root, ExceptSubpaths: work, Rule: pattern}
	except := work
	if !slices.Contains(strings.Split(pattern, "/"), ".git") {
		except = append(slices.Clone(work), filepath.Join(root, ".git"))
	}
	var out []HardDenyWriteSpec
	add := func(glob string, folder bool) bool {
		layer := layer
		if folder {
			// An approval opens one file, never the folder it lies in.
			layer = FloorRuleRefused
		}
		expression, err := pathglob.Expression(glob, root)
		if errors.Is(err, pathglob.ErrInexpressible) {
			return false
		}
		if err == nil {
			out = append(out, HardDenyWriteSpec{
				Layer: layer, Subpath: root, Regex: expression, ExceptSubpaths: except, Rule: pattern,
				Glob: glob, Folder: folder,
			})
		}
		return true
	}
	globs := pathglob.Below(pattern, root)
	// A rule may name its files from the attached folder, as calls do.
	if relative := filepath.ToSlash(pattern); !strings.HasPrefix(relative, "/") && strings.Contains(relative, "/") && !slices.Contains(globs, relative) {
		globs = append(globs, relative)
	}
	for _, below := range globs {
		if !add(below, false) {
			return []HardDenyWriteSpec{whole}
		}
		for _, folder := range pathglob.Folders(below) {
			if !add(folder, true) {
				return []HardDenyWriteSpec{whole}
			}
		}
	}
	return out
}
