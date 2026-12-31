package gitrelations

import (
	"cmp"
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// changePaths projects a whole Git change into the requested root. A valid
// path is never empty, so an empty filter selects every visible path.
type changePaths struct {
	prefix  string
	filter  string
	visible func(string) bool
}

func (r *Reader) changePaths(req recordrelations.Request, subPrefix string) (*changePaths, int64) {
	p := &changePaths{visible: r.cfg.PathVisible}
	if subPrefix != "" {
		p.prefix = subPrefix + "/"
	}
	if value, filtered := req.Equal["path"]; filtered {
		path, ok := value.(string)
		if !ok {
			return nil, 0
		}
		name, skipped := p.rootPath(path)
		if name == "" {
			return nil, skipped
		}
		p.filter = name
	}
	return p, 0
}

// Only unnameable paths inside the root count toward an incomplete result.
func (p *changePaths) rootPath(path string) (string, int64) {
	if path == "." || !fs.ValidPath(path) || strings.Contains(path, "\\") {
		return "", 1
	}
	if p.visible != nil && !p.visible(path) {
		return "", 0
	}
	return path, 0
}

func (p *changePaths) repoPath(path string) (string, int64) {
	rel, inside := strings.CutPrefix(strings.TrimPrefix(path, "./"), p.prefix)
	if !inside {
		return "", 0
	}
	return p.rootPath(rel)
}

func (p *changePaths) matches(path string) bool {
	return p.filter == "" || p.filter == path
}

type projectedChange struct {
	path, oldPath string
	deletion      bool
	unnameable    int64
}

func (p *changePaths) project(path, oldPath string, renamed bool) projectedChange {
	dst, skipped := p.repoPath(path)
	var src string
	if oldPath != "" {
		var missing int64
		src, missing = p.repoPath(oldPath)
		skipped += missing
	}

	// Filter on the visible end. When only the source is visible, a
	// rename removes it but a copy leaves it in place.
	if !p.matches(cmp.Or(dst, src)) {
		return projectedChange{}
	}
	if dst != "" {
		return projectedChange{path: dst, oldPath: src, unnameable: skipped}
	}
	if renamed && src != "" {
		return projectedChange{path: src, deletion: true, unnameable: skipped}
	}
	return projectedChange{unnameable: skipped}
}
