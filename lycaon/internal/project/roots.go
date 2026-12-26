package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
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
		path := strings.TrimSpace(r.Path)
		if path == "" {
			continue
		}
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

// IsSingleRootForPath reports whether the folder at path is p's only attached root.
func IsSingleRootForPath(p *Project, path string) bool {
	if p == nil || strings.TrimSpace(path) == "" || !hasOneAttachedRoot(p) {
		return false
	}
	same, _ := folderAt(path).isRoot(p.Roots[0])
	return same
}

func hasOneAttachedRoot(p *Project) bool {
	return !p.IsDraft && len(p.Roots) == 1 && p.Roots[0].Kind != RootKindDraft
}

// FindAllByRootPath returns the projects that have the folder at path as a root,
// however links spell it, with single-root projects before multi-root projects
// and registry order preserved within each group. A root that cannot be resolved
// is no match.
func FindAllByRootPath(list []Project, path string) []Project {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	want := folderAt(path)
	var single, multi []Project
	for i := range list {
		if !slices.ContainsFunc(list[i].Roots, func(root Root) bool { same, _ := want.isRoot(root); return same }) {
			continue
		}
		if hasOneAttachedRoot(&list[i]) {
			single = append(single, list[i])
		} else {
			multi = append(multi, list[i])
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

// ResolveExistingDir returns the absolute path when path exists and is a directory.
func ResolveExistingDir(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", ErrInvalidPath
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidPath, err)
	}
	abs = filepath.Clean(abs)

	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %s", ErrPathNotFound, abs)
		}
		return "", err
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
