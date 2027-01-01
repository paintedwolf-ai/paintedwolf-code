package projectpaths

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// GlobFiles is pathname expansion's view of one invocation's logical paths.
// Directories list through the held-root confined walk, and a candidate is a
// match only when an ordinary read operand of it would be admitted. Symbolic
// links are entries, never directories, so a walk never traverses one, except
// along an attached root's own parent chain and, where the pattern writes the
// link, into a place outside that a person opened.
type GlobFiles struct {
	Paths     *ProgramPaths
	CheckRead func(context.Context, string) error
	// Review asks a person about a folder that the expansion may not list.
	Review ReadReview
	// asked names the places already put to a person for this expansion.
	asked []string
}

func (g GlobFiles) checkRead(ctx context.Context, path string) error {
	if g.CheckRead == nil {
		return nil
	}
	return g.CheckRead(ctx, globOperand(path))
}

var _ commandsurface.ReviewedGlobFiles = GlobFiles{}

// Reviewed gives the view that a person's answer about the refused folder opens.
func (g GlobFiles) Reviewed(ctx context.Context, refusal error) (commandsurface.GlobFiles, error) {
	var refused globRefusalError
	if !errors.As(refusal, &refused) || slices.Contains(g.asked, refused.path) {
		return nil, refusal
	}
	paths, err := g.Paths.Reviewed(ctx, refused.path, refused.err, g.Review)
	if err != nil {
		return nil, err
	}
	g.Paths, g.asked = paths, append(slices.Clone(g.asked), refused.path)
	return g, nil
}

// ReservedFolder identifies missing database variables before globbing.
func (GlobFiles) ReservedFolder(name string) bool { return workspace.NamespaceName(name) }

func (g GlobFiles) ListDir(ctx context.Context, dir string, maximum int) ([]commandsurface.GlobEntry, error) {
	if _, managed, err := g.Paths.DatabaseDirectory(ctx, dir); managed {
		if err != nil {
			return nil, err
		}
		entries, err := g.Paths.context.Host.Databases.Visible(ctx)
		if err != nil {
			return nil, err
		}
		var out []commandsurface.GlobEntry
		for _, e := range entries {
			out = append(out, commandsurface.GlobEntry{Name: e.Name})
			if maximum > 0 && len(out) > maximum {
				break
			}
		}
		return out, nil
	}
	if err := g.checkRead(ctx, dir); err != nil {
		return nil, err
	}
	bound, err := g.Paths.Bind(ctx, globOperand(dir), false)
	if err != nil || bound.Null {
		return nil, globRefusal(dir, err)
	}
	file, err := bound.Open()
	if err != nil {
		return nil, globRefusal(dir, err)
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.IsDir() {
		return nil, globRefusal(dir, err)
	}
	listed, err := file.ReadDir(maximum + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, globRefusal(dir, err)
	}
	entries := make([]commandsurface.GlobEntry, 0, len(listed))
	for _, entry := range listed {
		childAbs := bound.Resolved.Abs + string(filepath.Separator) + entry.Name()
		if settingsoverlay.HasRecoverySegment(childAbs) || settingsoverlay.IsRecoveryOnlyDir(childAbs) {
			continue
		}
		link := entry.Type()&os.ModeSymlink != 0
		entries = append(entries, commandsurface.GlobEntry{Name: entry.Name(), Dir: entry.IsDir() && !link, Link: link})
	}
	return entries, nil
}

// Entry reports a literal component without following a final link.
// Ancestors of an attached root allow traversal without observation.
func (g GlobFiles) Entry(ctx context.Context, path string) (commandsurface.GlobEntry, bool, error) {
	if e, ok, err := g.databaseEntry(ctx, path); ok {
		return e, err == nil, err
	}
	if g.rootParent(path) {
		return commandsurface.GlobEntry{Dir: true}, true, ctx.Err()
	}
	if err := g.checkRead(ctx, path); err != nil {
		return commandsurface.GlobEntry{}, false, err
	}
	bound, err := g.Paths.Bind(ctx, globOperand(path), false)
	if err != nil {
		return commandsurface.GlobEntry{}, false, globRefusal(path, err)
	}
	if bound.Null {
		return commandsurface.GlobEntry{}, false, nil
	}
	if settingsoverlay.IsRecoveryRelPath(bound.Resolved.ScopeRel) || settingsoverlay.HasRecoverySegment(bound.Resolved.Abs) || settingsoverlay.IsRecoveryOnlyDir(bound.Resolved.Abs) {
		return commandsurface.GlobEntry{}, false, nil
	}
	stat, err := bound.Stat(false)
	if err != nil {
		return commandsurface.GlobEntry{}, false, globRefusal(path, err)
	}
	link := stat.Mode&os.ModeSymlink != 0
	found := commandsurface.GlobEntry{Dir: stat.Mode.IsDir() && !link, Link: link}
	if place := g.Paths.Place(path, false); link && g.Review != nil && filepath.IsAbs(place) && place != g.Paths.Absolute(path) {
		found.Refused = globRefusal(path, surveyPathEscapeReject(g.Paths.context, path))
	}
	return found, true, nil
}

// Admit applies the invocation's read authority, with its boundary, to the
// candidate's coordinates beneath its admitted root.
func (g GlobFiles) Admit(ctx context.Context, path string) (bool, error) {
	if _, ok, err := g.databaseEntry(ctx, path); ok {
		return err == nil, err
	}
	if g.rootParent(path) {
		return ctx.Err() == nil, ctx.Err()
	}
	if err := g.checkRead(ctx, path); err != nil {
		return false, err
	}
	bound, err := g.Paths.Bind(ctx, globOperand(path), false)
	if err == nil && bound.Null {
		return false, nil
	}
	if err == nil {
		_, err = bound.Stat(false)
	}
	if err != nil {
		return false, globRefusal(path, err)
	}
	return true, nil
}

// rootParent reports a proper ancestor of an attached root, in either the
// root's own spelling or its canonical one. A walk passes through it to reach
// the root, even across a symbolic link such as a system temporary directory;
// listing it still needs read authority.
func (g GlobFiles) rootParent(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	_, ok := g.Paths.rootParents[filepath.Clean(filepath.FromSlash(path))]
	return ok
}

// rootParentChains resolves each root's parent chain once per invocation.
func rootParentChains(roots []string) map[string]struct{} {
	parents := map[string]struct{}{}
	for _, root := range roots {
		for _, spelling := range []string{filepath.Clean(root), fspath.CanonicalPath(root)} {
			if !filepath.IsAbs(spelling) {
				continue
			}
			for child, dir := spelling, filepath.Dir(spelling); dir != child; child, dir = dir, filepath.Dir(dir) {
				parents[dir] = struct{}{}
			}
		}
	}
	return parents
}

func globOperand(path string) string {
	if path == "" {
		return "."
	}
	return path
}

type globRefusalError struct {
	path string
	err  error
}

func (e globRefusalError) Error() string   { return e.err.Error() }
func (e globRefusalError) Unwrap() error   { return e.err }
func (globRefusalError) GlobRefusal() bool { return true }

// Only path refusals may yield to a permitted sibling. Resource limits and
// cancellation stop the walk, and a missing path is simply not a match.
func globRefusal(path string, err error) error {
	var pathErr *PathError
	var reject *toolrejection.ToolReject
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.As(err, &pathErr) && pathErr.Code == policycode.CommandLimitExceeded:
		return err
	case errors.As(err, &reject):
		if reject.Code == policycode.CommandLimitExceeded {
			return err
		}
		return globRefusalError{path: path, err: err}
	}
	if ref, ok := osrefusal.Classify(err, globOperand(path)); ok {
		data := ref.Facts()
		data["creation_required"] = false
		return globRefusalError{path: path, err: toolrejection.Restate(err, &toolrejection.ToolReject{Code: policycode.SystemPathUnavailable, Data: data})}
	}
	return nil
}
