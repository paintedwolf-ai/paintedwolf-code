package command

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/tools"
)

const (
	maxAreaSampleNames = 6
	maxAreaDirEntries  = 256
)

// directoryListing returns the listing of the directory a file was read in. It
// runs only if a note is about that directory, under the authority of the read:
// the caller's rules travel in ctx. A listing that could not be finished is
// empty, so that no count is too low and no guide is missing without a sign.
func directoryListing(ctx context.Context, in areaReadInput) func(context.Context) guidance.SourceNavDirectory {
	if !in.allowDiskMetadata || in.viewRoot == "" {
		return nil
	}
	viewRoot, dirRel, allow := in.viewRoot, in.dirRel, in.allowRead
	if allow == nil {
		allow = func(context.Context, string, bool) (bool, error) { return true, nil }
	}
	return func(noteCtx context.Context) guidance.SourceNavDirectory {
		readCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		defer context.AfterFunc(noteCtx, cancel)()
		rootFS, err := os.OpenRoot(viewRoot)
		if err != nil {
			return guidance.SourceNavDirectory{}
		}
		defer func() { _ = rootFS.Close() }()
		relDir, ok := noSymlinkAncestors(rootFS, dirRel)
		if !ok {
			return guidance.SourceNavDirectory{}
		}
		listed, err := collectAuthorizedDirEntries(readCtx, rootFS, viewRoot, relDir, allow)
		if err != nil {
			return guidance.SourceNavDirectory{}
		}
		if listed.NearestGuides, err = findNearestGuides(readCtx, rootFS, viewRoot, relDir, allow); err != nil {
			return guidance.SourceNavDirectory{}
		}
		return listed
	}
}

// noSymlinkAncestors verifies that every component of rel under rootFS is a
// real directory (never a symlink) before listing or probing guides.
func noSymlinkAncestors(rootFS *os.Root, dirRel string) (string, bool) {
	clean := filepath.Clean(filepath.FromSlash(dirRel))
	if clean == "" || clean == "." {
		return ".", true
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	parts := strings.Split(clean, string(filepath.Separator))
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = filepath.Join(cur, p)
		}
		info, err := rootFS.Lstat(cur)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
	}
	return clean, true
}

func collectAuthorizedDirEntries(
	ctx context.Context,
	rootFS *os.Root,
	viewRoot, relDir string,
	allowRead tools.NameCheck,
) (listed guidance.SourceNavDirectory, err error) {
	absDir := filepath.Join(viewRoot, relDir)
	f, err := rootFS.Open(relDir)
	if err != nil {
		return listed, err
	}
	defer func() { _ = f.Close() }()

	// Bounded single-batch ReadDir(maxAreaDirEntries+1) avoids reading giant
	// directories into memory and detects truncation so counts are never
	// reported as exact when truncated.
	entries, err := f.ReadDir(maxAreaDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return listed, err
	}
	listed.Truncated = len(entries) > maxAreaDirEntries
	if listed.Truncated {
		entries = entries[:maxAreaDirEntries]
	}

	for _, e := range entries {
		if ctx.Err() != nil {
			return listed, ctx.Err()
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		// Never disclose symlinked entries.
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		entryAbs := filepath.Join(absDir, name)
		if allowed, err := allowRead(ctx, entryAbs, e.IsDir()); err != nil {
			return listed, err
		} else if !allowed {
			continue
		}
		if e.IsDir() {
			listed.Dirs++
		} else {
			listed.Files++
		}
		if len(listed.SampleNames) < maxAreaSampleNames {
			listed.SampleNames = append(listed.SampleNames, name)
		}
	}
	sort.Strings(listed.SampleNames)
	listed.Known = true
	return listed, nil
}

func findNearestGuides(ctx context.Context, rootFS *os.Root, viewRoot, relDir string, allowRead tools.NameCheck) ([]string, error) {
	cur := relDir
	var guides []string
	for depth := 0; depth < 16; depth++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, candidate := range []string{"AGENTS.md", "README.md", "README"} {
			relPath := filepath.Join(cur, candidate)
			if allowed, err := allowRead(ctx, filepath.Join(viewRoot, relPath), false); err != nil {
				return nil, err
			} else if !allowed {
				continue
			}
			// Lstat under rootFS never follows a symlinked guide.
			info, err := rootFS.Lstat(relPath)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if err == nil && info.Mode().IsRegular() {
				guides = append(guides, filepath.ToSlash(relPath))
			}
		}
		if cur == "." || len(guides) >= 2 {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return guides, nil
}
