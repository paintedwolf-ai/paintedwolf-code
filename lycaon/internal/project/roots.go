package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
)

// SourceID binds source effects to the durable project identity.
func (p *Project) SourceID() string {
	if p == nil {
		return ""
	}
	return p.ID
}

// SourceRoots returns every attached root for source operations, primary first.
func (p *Project) SourceRoots() []projectroot.RootRef {
	if p == nil || len(p.Roots) == 0 {
		return nil
	}
	out := make([]projectroot.RootRef, 0, len(p.Roots))
	for _, r := range primaryFirst(p.Roots) {
		out = append(out, rootRefFrom(r))
	}
	return out
}

// ObservationRoots returns the folders eligible for automatic project reads.
// The first observable folder supplies the observation primary.
func ObservationRoots(p *Project) []Root {
	if p == nil || len(p.Roots) == 0 {
		return nil
	}
	out := make([]Root, 0, len(p.Roots))
	primaryRestricted := false
	for _, r := range primaryFirst(p.Roots) {
		if !confine.PathObservationRestricted(r.Path) {
			out = append(out, r)
		} else if r.IsPrimary {
			primaryRestricted = true
		}
	}
	if primaryRestricted && len(out) > 0 {
		out[0].IsPrimary = true
	}
	return out
}

// RootPaths returns unique automatic observation paths, primary first.
func RootPaths(p *Project) []string {
	roots := ObservationRoots(p)
	out := make([]string, 0, len(roots))
	seen := make(map[string]struct{}, len(roots))
	for _, r := range roots {
		if strings.TrimSpace(r.Path) == "" {
			continue
		}
		path := r.Path
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// RootRefsFrom returns roots for automatic observation and standing tool scope.
func RootRefsFrom(p *Project) []projectroot.RootRef {
	roots := ObservationRoots(p)
	if len(roots) == 0 {
		return nil
	}
	out := make([]projectroot.RootRef, 0, len(roots))
	for _, r := range roots {
		out = append(out, rootRefFrom(r))
	}
	return out
}

func primaryFirst(roots []Root) []Root {
	out := make([]Root, 0, len(roots))
	for _, r := range roots {
		if r.IsPrimary {
			out = append(out, r)
		}
	}
	for _, r := range roots {
		if !r.IsPrimary {
			out = append(out, r)
		}
	}
	return out
}

// IsSingleRootForPath reports whether resolved is p's only attached root.
func IsSingleRootForPath(p *Project, resolved string) bool {
	if p == nil || p.IsDraft || strings.TrimSpace(resolved) == "" || len(p.Roots) != 1 {
		return false
	}
	return p.Roots[0].Kind != RootKindDraft && p.Roots[0].Path == resolved
}

// FindAllByRootPath returns projects containing resolved as a root, with single-root
// projects before multi-root projects and registry order preserved within each group.
func FindAllByRootPath(list []Project, resolved string) []Project {
	if strings.TrimSpace(resolved) == "" {
		return nil
	}
	var single, multi []Project
	for _, p := range list {
		matched := false
		for _, r := range p.Roots {
			if r.Path == resolved {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if IsSingleRootForPath(&p, resolved) {
			single = append(single, p)
		} else {
			multi = append(multi, p)
		}
	}
	return append(single, multi...)
}

func rootRefFrom(r Root) projectroot.RootRef {
	return projectroot.RootRef{
		ID:        r.ID,
		Label:     r.Label,
		Variable:  r.Variable,
		Path:      r.Path,
		IsPrimary: r.IsPrimary,
		Outside:   r.Kind == RootKindOutside,
	}
}

func hasEdgeWhitespace(p string) bool {
	return strings.TrimSpace(p) != p || strings.TrimSpace(filepath.Base(filepath.Clean(p))) != filepath.Base(filepath.Clean(p))
}

// absoluteSpelling makes path absolute without folding "..": after a link, ".."
// is the parent of the link's target, which only the disk can tell.
func absoluteSpelling(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return cwd + string(filepath.Separator) + path, nil
}

// ResolveExistingDir returns the absolute path when path exists and is a directory
// that a project can have.
func ResolveExistingDir(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", ErrInvalidPath
	}
	if hasEdgeWhitespace(path) {
		return "", fmt.Errorf("%w: %q: a folder whose name begins or ends with whitespace cannot be used as a project folder", ErrInvalidPath, path)
	}

	abs, err := absoluteSpelling(path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidPath, err)
	}

	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %s", ErrPathNotFound, abs)
		}
		return "", err
	}
	if hasEdgeWhitespace(resolved) {
		return "", fmt.Errorf("%w: %q: a folder whose name begins or ends with whitespace cannot be used as a project folder", ErrInvalidPath, resolved)
	}

	info, err := os.Stat(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %s", ErrPathNotFound, resolved)
		}
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrNotDirectory, resolved)
	}
	base, err := configdir.Root()
	if err != nil {
		return "", err
	}
	if fspath.NewRootMatcher(enginepaths.ProjectRemovalsRootUnder(base)).Contains(resolved) {
		return "", fmt.Errorf("%w: %q: this folder holds deleted projects until they are removed", ErrInvalidPath, resolved)
	}
	return resolved, nil
}

const gitRemoteHashTimeout = 3 * time.Second

// gitRemoteHash identifies origin's repository under a bounded timeout, so ssh and https
// spellings of one repository hash alike.
func gitRemoteHash(ctx context.Context, dir string) string {
	if confine.PathObservationRestricted(dir) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, gitRemoteHashTimeout)
	defer cancel()
	out, code, err := gitexec.Run(gitexec.WithHostPurpose(ctx, "project_identity"), dir, []string{"remote", "get-url", "origin"}, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Timeout: gitRemoteHashTimeout,
	})
	if err != nil || code != 0 {
		return ""
	}
	url := strings.TrimSpace(string(out))
	if repo := projectsource.SourceRemoteRepo(url); repo != "" {
		url = repo
	}
	if url == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(url))
	return hex.EncodeToString(sum[:])
}
