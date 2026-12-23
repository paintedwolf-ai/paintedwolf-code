package command

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
)

const (
	maxAreaSampleNames = 6
	maxAreaDirEntries  = 256
)

// directoryListing returns the listing of the directory a file was read in. It
// runs only if a note is about that directory, under the authority of the read:
// the caller's rules travel in ctx.
func directoryListing(ctx context.Context, in areaReadInput) func(context.Context) guidance.SourceNavDirectory {
	if !in.allowDiskMetadata || in.viewRoot == "" {
		return nil
	}
	viewRoot, dirRel, allow := in.viewRoot, in.dirRel, in.allowRead
	return func(noteCtx context.Context) guidance.SourceNavDirectory {
		readCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		defer context.AfterFunc(noteCtx, cancel)()
		rootFS, err := os.OpenRoot(viewRoot)
		if err != nil {
			return guidance.SourceNavDirectory{}
		}
		defer func() { _ = rootFS.Close() }()
		var allowRead func(string, bool) bool
		if allow != nil {
			allowRead = func(absPath string, dir bool) bool { return allow(readCtx, absPath, dir) }
		}
		listed := collectAuthorizedDirEntries(readCtx, rootFS, viewRoot, dirRel, allowRead)
		listed.NearestGuides = findNearestGuides(readCtx, rootFS, viewRoot, dirRel, allowRead)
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
	viewRoot, dirRel string,
	allowRead func(absPath string, dir bool) bool,
) (listed guidance.SourceNavDirectory) {
	relDir, ok := noSymlinkAncestors(rootFS, dirRel)
	if !ok {
		return guidance.SourceNavDirectory{}
	}
	var absDir string
	if relDir == "." {
		absDir = viewRoot
	} else {
		absDir = filepath.Join(viewRoot, relDir)
	}
	f, err := rootFS.Open(relDir)
	if err != nil {
		return guidance.SourceNavDirectory{}
	}
	defer func() { _ = f.Close() }()

	// Bounded single-batch ReadDir(maxAreaDirEntries+1) avoids reading giant
	// directories into memory and detects truncation so counts are never
	// reported as exact when truncated.
	entries, err := f.ReadDir(maxAreaDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return guidance.SourceNavDirectory{}
	}
	listed.Truncated = len(entries) > maxAreaDirEntries
	if listed.Truncated {
		entries = entries[:maxAreaDirEntries]
	}

	for _, e := range entries {
		if ctx.Err() != nil {
			return guidance.SourceNavDirectory{}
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
		if allowRead != nil && !allowRead(entryAbs, e.IsDir()) {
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
	// allowRead also answers false when the call ends during its check.
	if ctx.Err() != nil {
		return guidance.SourceNavDirectory{}
	}
	sort.Strings(listed.SampleNames)
	listed.Known = true
	return listed
}

func findNearestGuides(ctx context.Context, rootFS *os.Root, viewRoot, dirRel string, allowRead func(absPath string, dir bool) bool) []string {
	if rootFS == nil || viewRoot == "" || ctx.Err() != nil {
		return nil
	}
	cur, ok := noSymlinkAncestors(rootFS, dirRel)
	if !ok {
		return nil
	}
	var guides []string
	seen := make(map[string]bool)
	for depth := 0; depth < 16; depth++ {
		if ctx.Err() != nil {
			break
		}
		var absDir string
		if cur == "." {
			absDir = viewRoot
		} else {
			absDir = filepath.Join(viewRoot, cur)
		}
		for _, candidate := range []string{"AGENTS.md", "README.md", "README"} {
			full := filepath.Join(absDir, candidate)
			if allowRead != nil && !allowRead(full, false) {
				continue
			}
			relPath := candidate
			if cur != "." {
				relPath = filepath.Join(cur, candidate)
			}
			// Use rootFS.Lstat + IsRegular so symlinked ancestors or guides are never disclosed.
			if info, err := rootFS.Lstat(relPath); err == nil && info.Mode().IsRegular() {
				slashRel := filepath.ToSlash(relPath)
				if !seen[slashRel] {
					seen[slashRel] = true
					guides = append(guides, slashRel)
				}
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
	return guides
}
