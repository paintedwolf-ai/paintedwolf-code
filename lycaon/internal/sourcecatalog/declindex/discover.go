package declindex

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

func boundaryPath(boundary BoundaryFunc, rel string, isDir bool) string {
	if boundary == nil {
		return ""
	}
	return boundary(rel, isDir)
}

func pathVisible(pathAllowed func(string, Scope) bool, rel string, scope Scope) bool {
	if pathAllowed == nil {
		return true
	}
	return pathAllowed(rel, scope)
}

func discoveryReason(err error) IncompleteReason {
	if errors.Is(err, os.ErrPermission) {
		return ReasonPermissionDenied
	}
	return ReasonDiscoveryError
}

// isIndexableFile reports whether info describes a regular, non-symlink file
// that belongs in the declaration index.
func isIndexableFile(info os.FileInfo) bool {
	return info != nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

// resolveStartRelInRoot stats startRel without following symlinks in any
// component and resolves each segment's exact spelling from its parent
// directory's listing so case-insensitive or Unicode-normalizing filesystems
// never emit a caller spelling that differs from the listing.
func resolveStartRelInRoot(osRoot *os.Root, opener *rootFileOpener, startRel string) (string, os.FileInfo, bool, error) {
	info, err := lstatInRoot(osRoot, opener, filepath.FromSlash(startRel))
	if err != nil {
		return "", nil, isPathNotInInventoryErr(err), err
	}
	if startRel == "." {
		return ".", info, false, nil
	}
	spelled, err := listingSpelling(osRoot, opener, startRel)
	if err != nil {
		return "", nil, false, err
	}
	return spelled, info, false, nil
}

// listingSpelling returns startRel with each segment spelled as its parent
// directory listing reports it, matching by exact name first and then by
// sameRootFile identity, returning an error if any parent directory cannot be
// opened/listed or a candidate lookup fails for a reason other than absence.
func listingSpelling(osRoot *os.Root, opener *rootFileOpener, startRel string) (string, error) {
	parts := strings.Split(startRel, "/")
	curDir := "."
	resolved := make([]string, 0, len(parts))
	for _, seg := range parts {
		dirFile, openErr := openDirectoryInRoot(osRoot, opener, curDir)
		if openErr != nil {
			return "", openErr
		}
		entries, readErr := dirFile.ReadDir(-1)
		_ = dirFile.Close()
		if readErr != nil {
			return "", readErr
		}
		matched := ""
		for _, e := range entries {
			if e.Name() == seg {
				matched = seg
				break
			}
		}
		if matched == "" {
			wantRel := seg
			if curDir != "." {
				wantRel = path.Join(curDir, seg)
			}
			wantInfo, statErr := lstatInRoot(osRoot, opener, filepath.FromSlash(wantRel))
			if statErr != nil {
				return "", statErr
			}
			var matchErr error
			matched, matchErr = matchEntryByIdentity(entries, curDir, wantInfo, func(rel string) (os.FileInfo, error) {
				return lstatInRoot(osRoot, opener, filepath.FromSlash(rel))
			})
			if matchErr != nil {
				return "", matchErr
			}
		}
		resolved = append(resolved, matched)
		curDir = path.Join(resolved...)
	}
	return path.Join(resolved...), nil
}

func matchEntryByIdentity(
	entries []os.DirEntry,
	curDir string,
	wantInfo os.FileInfo,
	lstat func(rel string) (os.FileInfo, error),
) (string, error) {
	for _, e := range entries {
		candRel := e.Name()
		if curDir != "." {
			candRel = path.Join(curDir, candRel)
		}
		candInfo, candErr := lstat(candRel)
		if candErr != nil {
			if errors.Is(candErr, fs.ErrNotExist) {
				continue
			}
			return "", candErr
		}
		if sameRootFile(wantInfo, candInfo) {
			return e.Name(), nil
		}
	}
	return "", os.ErrInvalid
}

// discoverFilesFromRoot walks the held os.Root within the caller's admitted
// scope, ancestor, and file filters, skipping denied directories and files
// before Lstat/Open while preserving admitted directory/stat/permission errors
// in coverage rather than dropping them.
func discoverFilesFromRoot(
	ctx context.Context,
	osRoot *os.Root,
	opener *rootFileOpener,
	boundary BoundaryFunc,
	subtree string,
	scope Scope,
	admits func(string) bool,
	admitsDir func(string) bool,
	pathAllowed func(string, Scope) bool,
	stampOf func(os.FileInfo) FileStamp,
	skipRegularLstat bool,
) ([]DiscoveredFile, []DeclarationFileError, bool, []IncompleteReason, bool, string, error) {
	startRel := "."
	if subtree != "" && subtree != "." {
		startRel = subtree
		if !callerAdmitsDir(startRel, scope, boundary, admitsDir, pathAllowed) &&
			!callerAdmitsFile(startRel, scope, boundary, admits, admitsDir, pathAllowed) {
			return nil, nil, false, nil, false, startRel, nil
		}
	}
	resolvedStart, info, notInInventory, err := resolveStartRelInRoot(osRoot, opener, startRel)
	if err != nil {
		if notInInventory {
			return nil, nil, false, nil, false, startRel, nil
		}
		return nil, []DeclarationFileError{{Path: startRel, Error: err.Error()}}, true, []IncompleteReason{discoveryReason(err)}, false, startRel, nil
	}
	startRel = resolvedStart
	if !info.IsDir() {
		if isIndexableFile(info) {
			if startRel != "." && fs.ValidPath(startRel) && callerAdmitsFile(startRel, scope, boundary, admits, admitsDir, pathAllowed) {
				return []DiscoveredFile{{
					Path:        startRel,
					RevisionKey: FormatRevisionKey(info, stampOf(info)),
				}}, nil, false, nil, false, startRel, nil
			}
		}
		return nil, nil, false, nil, false, startRel, nil
	}
	if startRel != "." && !callerAdmitsDir(startRel, scope, boundary, admitsDir, pathAllowed) {
		return nil, nil, false, nil, false, startRel, nil
	}
	if startRel == "." && boundaryPath(boundary, ".", true) != "" {
		return nil, nil, false, nil, false, startRel, nil
	}

	var (
		out             []DiscoveredFile
		discErrors      []DeclarationFileError
		incomplete      bool
		reasons         []IncompleteReason
		skippedByAdmits bool
		stack           = []string{startRel}
		boundaryCache   = make(map[string]bool)
	)
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, nil, false, startRel, err
		}
		dirRel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		dirFile, openErr := openDirectoryInRoot(osRoot, opener, dirRel)
		if openErr != nil {
			incomplete = true
			reasons = appendUniqueReason(reasons, discoveryReason(openErr))
			discErrors = append(discErrors, DeclarationFileError{Path: dirRel, Error: openErr.Error()})
			continue
		}
		entries, readErr := dirFile.ReadDir(-1)
		_ = dirFile.Close()
		if readErr != nil {
			incomplete = true
			reasons = appendUniqueReason(reasons, discoveryReason(readErr))
			discErrors = append(discErrors, DeclarationFileError{Path: dirRel, Error: readErr.Error()})
			continue
		}

		for _, d := range entries {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, nil, false, startRel, err
			}
			name := d.Name()
			childRel := name
			if dirRel != "." {
				childRel = path.Join(dirRel, name)
			}
			// Never follow symlinks in the shared declaration inventory.
			if d.Type()&os.ModeSymlink != 0 {
				continue
			}
			if d.IsDir() {
				if !callerAdmitsDir(childRel, scope, boundary, admitsDir, pathAllowed) {
					if admitsDir != nil && pathVisible(pathAllowed, childRel, scope) && boundaryPath(boundary, childRel, true) == "" {
						skippedByAdmits = true
					}
					continue
				}
				stack = append(stack, childRel)
				continue
			}
			if !callerAdmitsFileWithBoundaryCache(childRel, scope, boundary, admits, admitsDir, pathAllowed, boundaryCache) {
				if (admits != nil || admitsDir != nil) && callerAdmitsFileWithBoundaryCache(childRel, scope, boundary, nil, nil, pathAllowed, boundaryCache) {
					skippedByAdmits = true
				}
				continue
			}
			// On a cold scan of an empty store, defer per-file Lstat to the parallel
			// scanOneFile workers (which still enforce Lstat, non-symlink, Open, and
			// SameFile checks) instead of performing N serial Lstats during discovery.
			if skipRegularLstat && d.Type().IsRegular() {
				out = append(out, DiscoveredFile{Path: childRel})
				continue
			}
			fi, infoErr := lstatInRoot(osRoot, opener, filepath.FromSlash(childRel))
			if infoErr != nil {
				if isPathNotInInventoryErr(infoErr) {
					continue
				}
				incomplete = true
				reasons = appendUniqueReason(reasons, discoveryReason(infoErr))
				discErrors = append(discErrors, DeclarationFileError{Path: childRel, Error: infoErr.Error()})
				continue
			}
			if !isIndexableFile(fi) {
				continue
			}
			out = append(out, DiscoveredFile{
				Path:        childRel,
				RevisionKey: FormatRevisionKey(fi, stampOf(fi)),
			})
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, discErrors, incomplete, reasons, skippedByAdmits, startRel, nil
}

func pathAdmitted(rel string, scope Scope, boundary BoundaryFunc, pathAllowed func(string, Scope) bool) bool {
	if !pathVisible(pathAllowed, rel, scope) || boundaryPath(boundary, rel, false) != "" {
		return false
	}
	return true
}

func ancestorsAdmitted(rel string, scope Scope, boundary BoundaryFunc, admitsDir func(string) bool, pathAllowed func(string, Scope) bool) bool {
	dir := path.Dir(rel)
	for dir != "." && dir != "/" && dir != "" {
		if !pathVisible(pathAllowed, dir, scope) || boundaryPath(boundary, dir, true) != "" {
			return false
		}
		if admitsDir != nil && !admitsDir(dir) {
			return false
		}
		dir = path.Dir(dir)
	}
	return true
}

func callerAdmitsDir(dirRel string, scope Scope, boundary BoundaryFunc, admitsDir func(string) bool, pathAllowed func(string, Scope) bool) bool {
	if dirRel == "" || dirRel == "." {
		return true
	}
	if !ancestorsAdmitted(dirRel, scope, boundary, admitsDir, pathAllowed) {
		return false
	}
	if !pathVisible(pathAllowed, dirRel, scope) || boundaryPath(boundary, dirRel, true) != "" {
		return false
	}
	if admitsDir != nil && !admitsDir(dirRel) {
		return false
	}
	return true
}

func policyDirAllowed(dir string, boundary BoundaryFunc, boundaryCache map[string]bool) bool {
	if boundaryCache != nil {
		if ok, cached := boundaryCache[dir]; cached {
			return ok
		}
	}
	ok := boundaryPath(boundary, dir, true) == ""
	if boundaryCache != nil {
		boundaryCache[dir] = ok
	}
	return ok
}

// callerAdmitsFileWithBoundaryCache preserves the exact ancestor-first ordering
// and per-call AdmitsDir/Admits semantics of callerAdmitsFile, caching only
// immutable policy directory boundary checks.
func callerAdmitsFileWithBoundaryCache(rel string, scope Scope, boundary BoundaryFunc, admits func(string) bool, admitsDir func(string) bool, pathAllowed func(string, Scope) bool, boundaryCache map[string]bool) bool {
	if !pathVisible(pathAllowed, rel, scope) {
		return false
	}
	if !policyDirAllowed(".", boundary, boundaryCache) {
		return false
	}
	dir := path.Dir(rel)
	for dir != "." && dir != "/" && dir != "" {
		if !pathVisible(pathAllowed, dir, scope) || !policyDirAllowed(dir, boundary, boundaryCache) {
			return false
		}
		if admitsDir != nil && !admitsDir(dir) {
			return false
		}
		dir = path.Dir(dir)
	}
	if admits != nil && !admits(rel) {
		return false
	}
	return true
}

// callerAdmitsFile checks scope, policy boundaries, ancestor directories, and leaf file admission.
func callerAdmitsFile(rel string, scope Scope, boundary BoundaryFunc, admits func(string) bool, admitsDir func(string) bool, pathAllowed func(string, Scope) bool) bool {
	if !pathAdmitted(rel, scope, boundary, pathAllowed) {
		return false
	}
	if !ancestorsAdmitted(rel, scope, boundary, admitsDir, pathAllowed) {
		return false
	}
	if admits != nil && !admits(rel) {
		return false
	}
	return true
}
