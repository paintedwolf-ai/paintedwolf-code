package workspace

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/sandbox"
)

type layeredSurveyDirEntry struct {
	name string
	mode fs.FileMode
	size int64
	mod  time.Time
}

func (d layeredSurveyDirEntry) Name() string               { return d.name }
func (d layeredSurveyDirEntry) IsDir() bool                { return d.mode.IsDir() }
func (d layeredSurveyDirEntry) Type() fs.FileMode          { return d.mode.Type() }
func (d layeredSurveyDirEntry) Info() (fs.FileInfo, error) { return d, nil }
func (d layeredSurveyDirEntry) Size() int64                { return d.size }
func (d layeredSurveyDirEntry) Mode() fs.FileMode          { return d.mode }
func (d layeredSurveyDirEntry) ModTime() time.Time         { return d.mod }
func (d layeredSurveyDirEntry) Sys() any                   { return nil }

// OverlayWorkspaceDivergencePaths returns workspace divergence paths without a baseline: O(changed)
// from a mounted view's consumer.Engine, and from a materialized view's stat manifest, which
// reads only files whose stat differs.
func OverlayWorkspaceDivergencePaths(ctx context.Context, branchRoot string) ([]string, bool, error) {
	eng, ok := consumer.LookupBranchEngine(branchRoot)
	if !ok || eng == nil {
		return materializedDivergencePaths(ctx, branchRoot)
	}
	paths, err := eng.DivergenceRelativePaths(ctx, "")
	return paths, true, err
}

func inventoryItemToSurveyEntry(branchRoot, childRel string, item consumer.InventoryEntry) sandbox.SurveyEntry {
	name := filepath.Base(filepath.FromSlash(childRel))
	mode := item.Mode
	switch item.Kind {
	case layeredfs.EntryDirectory:
		mode |= fs.ModeDir
	case layeredfs.EntrySymlink:
		mode |= fs.ModeSymlink
	default:
	}
	return sandbox.SurveyEntry{
		Rel: childRel, Abs: filepath.Join(branchRoot, filepath.FromSlash(childRel)),
		Depth: strings.Count(childRel, "/") + 1, IsDir: item.Kind == layeredfs.EntryDirectory,
		IsSymlink: item.Kind == layeredfs.EntrySymlink,
		DirEntry:  layeredSurveyDirEntry{name: name, mode: mode, size: item.Size, mod: item.ModTime},
	}
}

// OverlaySurveyReadDir lists one branch directory.
func OverlaySurveyReadDir(branchRoot, rel string, opts sandbox.SurveyOptions) ([]sandbox.SurveyEntry, error) {
	branchRoot = strings.TrimSpace(branchRoot)
	if branchRoot == "" || !filepath.IsAbs(branchRoot) {
		return nil, fmt.Errorf("absolute branch root required")
	}
	branchRoot = filepath.Clean(branchRoot)
	rel = strings.TrimSpace(rel)
	if filepath.IsAbs(filepath.FromSlash(rel)) || sandbox.HasParentTraversal(rel) {
		return nil, fmt.Errorf("invalid branch path %q", rel)
	}
	rel = strings.Trim(filepath.ToSlash(rel), "/")
	if eng, rootID, scopedRel, ok := consumer.ResolveBranchEnginePath(branchRoot, rel); ok && eng != nil {
		items, err := eng.ListDirectory(context.Background(), layeredfs.QualifiedPath{RootID: rootID, Rel: scopedRel}, "")
		if err != nil {
			return nil, err
		}
		out := make([]sandbox.SurveyEntry, 0, len(items))
		for _, item := range items {
			name := filepath.Base(filepath.FromSlash(item.Path.Rel))
			childRel := name
			if rel != "" && rel != "." {
				childRel = rel + "/" + name
			}
			se := inventoryItemToSurveyEntry(branchRoot, childRel, item)
			if !admitOverlayEntry(se.Rel, se.Abs, se.IsDir, opts) {
				continue
			}
			out = append(out, se)
		}
		return out, nil
	}
	root, err := os.OpenRoot(branchRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	openRel := "."
	branchDir := branchRoot
	if rel != "" && rel != "." {
		openRel = filepath.FromSlash(rel)
		linfo, err := root.Lstat(openRel)
		if err != nil {
			return nil, err
		}
		if !linfo.IsDir() {
			return nil, fmt.Errorf("branch path %q is not a directory", rel)
		}
		branchDir = filepath.Join(branchRoot, openRel)
	}
	dirFile, err := root.Open(openRel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirFile.Close() }()
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	out := make([]sandbox.SurveyEntry, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		childRel := name
		if rel != "" && rel != "." {
			childRel = rel + "/" + name
		}
		abs := filepath.Join(branchDir, name)
		if !admitOverlayEntry(childRel, abs, e.IsDir(), opts) {
			continue
		}
		if !e.IsDir() && !opts.IncludeVCSMetadata && sandbox.IsGitlinkDirEntry(name, abs, e) {
			continue
		}
		out = append(out, sandbox.SurveyEntry{
			Rel: childRel, Abs: abs, Depth: strings.Count(childRel, "/") + 1,
			IsDir: e.IsDir(), IsSymlink: e.Type()&fs.ModeSymlink != 0, DirEntry: e,
		})
	}
	return out, nil
}

// OverlaySurveyWalk walks a branch, using the indexed consumer overlay when available.
func OverlaySurveyWalk(ctx context.Context, branchRoot string, opts sandbox.SurveyOptions, fn func(sandbox.SurveyEntry) (sandbox.SurveyAction, error)) error {
	branchRoot = filepath.Clean(strings.TrimSpace(branchRoot))
	if eng, rootID, scopedRel, ok := consumer.ResolveBranchEnginePath(branchRoot, "."); ok && eng != nil && eng.HasIndex() {
		res, err := eng.SurveyBranch(ctx, consumer.SurveyOptions{RootIDs: []string{rootID}, PathPrefix: scopedRel})
		if err != nil {
			return err
		}
		dirs := make(map[string]bool)
		for _, item := range res.Entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			rel, below := consumer.DescendantRel(item.Path.Rel, scopedRel)
			if !below || !admitOverlayParents(branchRoot, rel, opts, dirs) {
				continue
			}
			entry := inventoryItemToSurveyEntry(branchRoot, rel, item)
			admitted, known := dirs[rel]
			if !known {
				admitted = admitOverlayEntry(rel, entry.Abs, entry.IsDir, opts)
			}
			if entry.IsDir {
				dirs[rel] = admitted
			}
			if !admitted {
				continue
			}
			action, err := fn(entry)
			if err != nil || action == sandbox.SurveyStop {
				return err
			}
			if action == sandbox.SurveySkipDir && entry.IsDir {
				dirs[rel] = false
			}
		}
		return nil
	}

	var walk func(rel string) error
	walk = func(rel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := OverlaySurveyReadDir(branchRoot, rel, opts) //nolint:contextcheck // The view listing reads the core, which takes no context.
		if err != nil {
			if os.IsNotExist(err) && rel != "." {
				return nil
			}
			return err
		}
		for _, entry := range entries {
			action, err := fn(entry)
			if err != nil || action == sandbox.SurveyStop {
				return err
			}
			if action == sandbox.SurveySkipDir {
				continue
			}
			if entry.IsDir && !entry.IsSymlink && (opts.MaxDepth <= 0 || entry.Depth < opts.MaxDepth) {
				if err := walk(entry.Rel); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(".")
}

func admitOverlayEntry(rel, abs string, dir bool, opts sandbox.SurveyOptions) bool {
	name := filepath.Base(rel)
	if !opts.IncludeHidden && sandbox.IsHiddenName(name) {
		return false
	}
	if dir && ((!opts.IncludeVCSMetadata && sandbox.IsVCSDirBaseName(name)) ||
		(!opts.IncludeEngineOverlay && sandbox.IsEngineOverlayBaseName(name))) {
		return false
	}
	if opts.MaxDepth > 0 && strings.Count(rel, "/") >= opts.MaxDepth {
		return false
	}
	return opts.Admit == nil || opts.Admit(rel, abs, dir)
}

// The index can still be warming when a private file appears. Ask about
// missing parents from the walk root down, without inventing directory rows.
func admitOverlayParents(root, rel string, opts sandbox.SurveyOptions, dirs map[string]bool) bool {
	var missing []string
	for {
		slash := strings.LastIndexByte(rel, '/')
		if slash < 0 {
			break
		}
		rel = rel[:slash]
		if allowed, known := dirs[rel]; known {
			if !allowed {
				return false
			}
			break
		}
		missing = append(missing, rel)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		dir := missing[i]
		allowed := admitOverlayEntry(dir, filepath.Join(root, dir), true, opts)
		dirs[dir] = allowed
		if !allowed {
			return false
		}
	}
	return true
}
