package projectpaths

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// GlobFiles is pathname expansion's view of one invocation's logical paths.
// Directories list through the held-root confined walk, and a candidate is a
// match only when an ordinary read operand of it would be admitted. Symbolic
// links are entries, never directories, so a walk never traverses one, except
// along an attached root's own parent chain.
type GlobFiles struct {
	Paths     *ProgramPaths
	CheckRead func(context.Context, string) error
}

func (g GlobFiles) checkRead(ctx context.Context, path string) error {
	if g.CheckRead == nil {
		return nil
	}
	return g.CheckRead(ctx, globOperand(path))
}

var _ commandsurface.GlobFiles = GlobFiles{}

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
		return nil, globDirRefusal(err)
	}
	file, err := bound.Open()
	if err != nil {
		return nil, globDirRefusal(err)
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.IsDir() {
		return nil, globRefusal(err)
	}
	listed, err := file.ReadDir(maximum + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, globRefusal(err)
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

// Entry reports a literal component without following a final link. A
// component outside read authority, such as an ancestor of an admitted root,
// is not observed: it continues the walk, and only an admitted directory
// beneath it can list or match.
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
		if refusal := globDirRefusal(err); refusal != nil {
			return commandsurface.GlobEntry{}, false, refusal
		}
		return commandsurface.GlobEntry{}, false, nil
	}
	if bound.Null {
		return commandsurface.GlobEntry{}, false, nil
	}
	if settingsoverlay.IsRecoveryRelPath(bound.Resolved.ScopeRel) || settingsoverlay.HasRecoverySegment(bound.Resolved.Abs) || settingsoverlay.IsRecoveryOnlyDir(bound.Resolved.Abs) {
		return commandsurface.GlobEntry{}, false, nil
	}
	stat, err := bound.Stat(false)
	if err != nil {
		return commandsurface.GlobEntry{}, false, globDirRefusal(err)
	}
	link := stat.Mode&os.ModeSymlink != 0
	return commandsurface.GlobEntry{Dir: stat.Mode.IsDir() && !link, Link: link}, true, nil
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
		return false, globRefusal(err)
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

// readableRootPaths collects every root that read binding can admit so
// wildcard walks pass through their ancestors to reach them.
func readableRootPaths(tc tools.ToolContext) []string {
	out := append([]string(nil), actionRootPaths(tc)...)
	for _, p := range []string{tc.Host.SessionScratchDir, tc.Host.HostDataDir} {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	out = append(out, tc.Files.GrantedWriteRoots...)
	out = append(out, tc.Files.ReadRoots...)
	for _, g := range tc.Files.ApprovedFileAccess {
		if p := strings.TrimSpace(g.Path); p != "" {
			out = append(out, p)
		}
	}
	if tc.Files.FileChangeReview != nil {
		for _, g := range tc.Files.PreparedFileAccess {
			if p := strings.TrimSpace(g.Path); p != "" {
				out = append(out, p)
			}
		}
	}
	grants := tc.Files.PathGrants
	if tc.Files.PathGrantsSource != nil {
		grants = tc.Files.PathGrantsSource(tc.ChatSessionID(), strings.TrimSpace(tc.Identity.ProjectID))
	}
	for _, g := range grants {
		if p := strings.TrimSpace(g.Path); p != "" {
			out = append(out, p)
		}
	}
	out = append(out, confine.DefaultReadRoots()...)
	return out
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

// globDirRefusal also keeps structured read refusals on the directory being
// walked so a refused folder surfaces its refusal instead of a missing match.
func globDirRefusal(err error) error {
	if refusal := globRefusal(err); refusal != nil {
		return refusal
	}
	var reject *toolrejection.ToolReject
	if errors.As(err, &reject) {
		return err
	}
	return nil
}

// globRefusal keeps cancellation and resource limits; any other refusal means
// the walk observes nothing at that path, and the literal word reaches the
// operation's own path authority.
func globRefusal(err error) error {
	var pathErr *PathError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.As(err, &pathErr) && pathErr.Code == policycode.CommandLimitExceeded:
		return err
	}
	return nil
}
