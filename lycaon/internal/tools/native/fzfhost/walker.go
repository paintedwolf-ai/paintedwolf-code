package fzfhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type heldWalker struct {
	host      *HostAuthority
	opts      fzf.HostWalkerOpts
	skip      []string
	roots     []string
	active    map[string]bool
	out       []string
	size      int64
	inspected int
}

// WalkFiles traverses admitted directories while preserving the selected link
// spellings. Directory targets are checked against every walker root and the
// active ancestry rather than treating a lexical path as traversal identity.
func (h *HostAuthority) WalkFiles(ctx context.Context, roots, skip []string, opts fzf.HostWalkerOpts) ([]string, error) {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return nil, err
	}
	if h.cfg.Paths == nil {
		return nil, &RefusalError{Code: policycode.FzfWalkerRefused, Effect: "walker", Reason: "no_path_owner"}
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	if len(roots) > h.cfg.MaxWalkerEntries {
		return nil, walkerLimit("entry_budget_exceeded")
	}
	w := heldWalker{host: h, opts: opts, skip: skip, active: make(map[string]bool)}
	for _, root := range roots {
		actual, err := h.cfg.Paths.Canonical(ctx, root)
		if err != nil {
			return nil, &RefusalError{Code: policycode.FzfWalkerRefused, Effect: "walker", Reason: "walker_root_refused", Detail: err.Error()}
		}
		w.roots = append(w.roots, actual)
	}
	for i, root := range roots {
		if err := w.walkRoot(ctx, root, w.roots[i]); err != nil {
			return nil, err
		}
	}
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return nil, err
	}
	slices.Sort(w.out)
	return w.out, nil
}

func (w *heldWalker) walkRoot(ctx context.Context, root, expected string) error {
	bound, err := w.host.cfg.Paths.Bind(ctx, root, false)
	if err != nil {
		return &RefusalError{Code: policycode.FzfWalkerRefused, Effect: "walker", Reason: "walker_root_refused", Detail: err.Error()}
	}
	dir, err := bound.OpenDir()
	if err != nil {
		return &RefusalError{Code: policycode.FzfWalkerRefused, Effect: "walker", Reason: "walker_open_refused", Detail: err.Error()}
	}
	defer func() { _ = dir.Close() }()
	actual, err := dir.AdmittedPath()
	if err != nil || actual != expected {
		return &RefusalError{Code: policycode.FzfWalkerRefused, Effect: "walker", Reason: "walker_root_changed"}
	}
	return w.walk(ctx, dir, actual)
}

func (w *heldWalker) walk(ctx context.Context, dir *projectpaths.BoundDir, actual string) error {
	if err := w.host.CheckCurrentAuthority(ctx); err != nil {
		return err
	}
	w.active[actual] = true
	defer delete(w.active, actual)
	remaining := w.host.cfg.MaxWalkerEntries - w.inspected
	// Charge membership before filtering, across all roots and aliases.
	names, err := dir.Names(projectpaths.DirectoryNames{IncludeHidden: true, Maximum: max(1, remaining)})
	if err != nil {
		var limit *projectpaths.DirectoryEntriesLimitError
		if errors.As(err, &limit) {
			return walkerLimit("entry_budget_exceeded")
		}
		return err
	}
	if len(names) > remaining {
		return walkerLimit("entry_budget_exceeded")
	}
	w.inspected += len(names)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !w.opts.Hidden && strings.HasPrefix(name, ".") {
			continue
		}
		if err := w.visit(ctx, dir, name); err != nil {
			return err
		}
	}
	return nil
}

func (w *heldWalker) visit(ctx context.Context, dir *projectpaths.BoundDir, name string) error {
	child, st, err := dir.StatChild(name)
	if err != nil {
		return w.skipUnavailable(ctx, dir)
	}
	if protectedpath.IsCredentialFile(child.Resolved.ScopeRel) {
		return nil
	}
	rel, err := filepath.Rel(w.host.cfg.Paths.Cwd().Abs, child.Resolved.Abs)
	if err != nil {
		return err
	}
	entry := filepath.ToSlash(rel)
	var destination string
	if st.Mode&os.ModeSymlink != 0 {
		var scope string
		st, destination, scope, err = dir.StatChildDestination(name)
		if err != nil {
			return w.skipUnavailable(ctx, dir)
		}
		if destination == "" || w.excludedTarget(scope, st.Mode.IsDir()) {
			return nil
		}
	}
	if !st.Mode.IsDir() {
		if w.opts.File {
			return w.add(entry)
		}
		return nil
	}
	if w.skipDirectory(name, entry) || destination != "" && (!w.opts.Follow || w.coversRoot(destination)) {
		return nil
	}
	return w.descend(ctx, dir, child, name, entry, destination)
}

func (w *heldWalker) excludedTarget(scope string, isDir bool) bool {
	if protectedpath.IsCredentialFile(scope) {
		return true
	}
	var prefix string
	parts := strings.Split(scope, "/")
	for i, name := range parts {
		if !w.opts.Hidden && strings.HasPrefix(name, ".") && name != "." {
			return true
		}
		if prefix != "" {
			prefix += "/"
		}
		prefix += name
		if (isDir || i < len(parts)-1) && w.skipDirectory(name, prefix) {
			return true
		}
	}
	return false
}

// A blocked or vanished child can be omitted only while the walk still
// holds its original admission. Errors from listing a directory propagate.
func (w *heldWalker) skipUnavailable(ctx context.Context, dir *projectpaths.BoundDir) error {
	if err := w.host.CheckCurrentAuthority(ctx); err != nil {
		return err
	}
	return dir.AdmitDirectoryRead()
}

func (w *heldWalker) descend(ctx context.Context, dir *projectpaths.BoundDir, child projectpaths.BoundPath, name, entry, destination string) error {
	var sub *projectpaths.BoundDir
	var err error
	if destination != "" {
		sub, err = child.OpenDir()
	} else {
		sub, err = dir.OpenChildDirectory(name)
	}
	if err != nil {
		return w.skipUnavailable(ctx, dir)
	}
	defer func() { _ = sub.Close() }()
	actual, err := sub.AdmittedPath()
	if err != nil {
		return err
	}
	if destination != "" && destination != actual {
		return &RefusalError{Code: policycode.FzfWalkerRefused, Effect: "walker", Reason: "walker_target_changed"}
	}
	if w.active[actual] {
		return nil
	}
	if w.opts.Dir {
		if err := w.add(entry + "/"); err != nil {
			return err
		}
	}
	return w.walk(ctx, sub, actual)
}

func (w *heldWalker) coversRoot(target string) bool {
	for _, root := range w.roots {
		if rel, err := filepath.Rel(target, root); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

func (w *heldWalker) skipDirectory(name, entry string) bool {
	for _, s := range w.skip {
		skip := filepath.ToSlash(s)
		if skip == name || skip == entry || strings.HasSuffix(entry, "/"+strings.TrimPrefix(skip, "/")) {
			return true
		}
	}
	return false
}

func (w *heldWalker) add(entry string) error {
	if len(w.out) >= w.host.cfg.MaxWalkerEntries {
		return walkerLimit("entry_budget_exceeded")
	}
	n := int64(len(entry)) + 1
	if n > w.host.cfg.MaxWalkerOutputBytes-w.size {
		return walkerLimit("output_budget_exceeded")
	}
	w.size += n
	w.out = append(w.out, entry)
	return nil
}

func walkerLimit(reason string) error {
	return &RefusalError{Code: policycode.FzfWalkerLimit, Effect: "walker", Reason: reason}
}
