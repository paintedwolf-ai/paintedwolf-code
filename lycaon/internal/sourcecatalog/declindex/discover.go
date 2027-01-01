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

	"github.com/lycaon/lycaon/internal/workcount"
)

// admission decides which paths one caller may see. It remembers the policy's
// answer for each directory, but asks the caller's own callbacks every time so
// that a revocation between two files is respected. It is for one goroutine.
type admission struct {
	scope       Scope
	pathAllowed func(string, Scope) bool
	boundary    Boundary
	admits      func(string) bool
	admitsDir   func(string) bool
	bounded     map[string]bool
}

func (m *Manager) admission(req Query) admission {
	return admission{
		scope: req.Scope, pathAllowed: m.pathAllowed, boundary: req.Boundary,
		admits: req.Admits, admitsDir: func(rel string) bool {
			if req.AdmitsDir != nil && !req.AdmitsDir(rel) {
				return false
			}
			if req.facts.AdmitsDir != nil && !req.facts.AdmitsDir(rel) {
				return false
			}
			return true
		}, bounded: make(map[string]bool),
	}
}

// fresh asks the policy again about every directory.
func (a admission) fresh() admission {
	a.bounded = make(map[string]bool)
	return a
}

// policy leaves out the caller's callbacks.
func (a admission) policy() admission {
	a.admits, a.admitsDir = nil, nil
	return a
}

func (a admission) inBounds(dir string) bool {
	if a.boundary.Path == nil {
		return true
	}
	out, known := a.bounded[dir]
	if !known {
		out = a.boundary.Path(dir) != ""
		a.bounded[dir] = out
	}
	return !out
}

// ancestors checks every directory above rel, so that a denied directory never
// exposes the paths below it to the caller's file callback.
func (a admission) ancestors(rel string) bool {
	for dir := path.Dir(rel); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if !a.oneDirectory(dir) {
			return false
		}
	}
	return true
}

func (a admission) oneDirectory(dir string) bool {
	return a.pathAllowed(dir, a.scope) && a.inBounds(dir) && (a.admitsDir == nil || a.admitsDir(dir))
}

func (a admission) directory(rel string) bool {
	return rel == "" || rel == "." || a.ancestors(rel) && a.oneDirectory(rel)
}

func (a admission) file(rel string) bool {
	return a.pathAllowed(rel, a.scope) && a.inBounds(".") && a.ancestors(rel) && (a.admits == nil || a.admits(rel))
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

// discovery is the file population that a question looks at.
type discovery struct {
	// start is the folder or file it began at, in the spelling of the tree.
	start string
	files []DiscoveredFile
	// all names every file of the population, admitted those the caller may read.
	all, admitted map[string]struct{}
	errors        []DeclarationFileError
	incomplete    bool
	reasons       []IncompleteReason
	// skipped means that the caller's own filter left something out.
	skipped   bool
	treeWalks int
}

// discover lists the files of the store's tree: from a clean catalog, which
// holds all of them, or else by walking what the caller may read. Files of an
// empty store are not examined before they are scanned.
func (m *Manager) discover(ctx context.Context, store *Store, osRoot *os.Root, opener *rootFileOpener, req Query, admit admission, catalog CleanIndex, empty bool) (discovery, error) {
	var (
		found discovery
		err   error
	)
	if catalog != nil {
		workcount.For("catalog_declaration_catalog_discoveries").Add(store.rootID, 1)
		found.start = req.SubtreePrefix
		found.files, err = catalog.DiscoverFiles(ctx)
	} else {
		declTreeWalks.Add(store.rootID, 1)
		found, err = discoverFilesFromRoot(ctx, osRoot, opener, req.SubtreePrefix, admit, m.stampOf, empty)
		found.treeWalks = 1
	}
	if err != nil {
		return discovery{}, err
	}
	found.all = make(map[string]struct{}, len(found.files))
	found.admitted = make(map[string]struct{}, len(found.files))
	for _, f := range found.files {
		found.all[f.Path] = struct{}{}
		// The walk returns only files that it admitted.
		if catalog == nil || admit.file(f.Path) {
			found.admitted[f.Path] = struct{}{}
		}
	}
	return found, nil
}

// discoverFilesFromRoot walks the held os.Root within the caller's admitted
// scope, ancestor, and file filters, skipping denied directories and files
// before Lstat/Open while preserving admitted directory/stat/permission errors
// in coverage rather than dropping them.
func discoverFilesFromRoot(
	ctx context.Context,
	osRoot *os.Root,
	opener *rootFileOpener,
	subtree string,
	admit admission,
	stampOf func(os.FileInfo) FileStamp,
	skipRegularLstat bool,
) (discovery, error) {
	startRel := "."
	if subtree != "" && subtree != "." {
		startRel = subtree
		if !admit.directory(startRel) && !admit.file(startRel) {
			return discovery{start: startRel}, nil
		}
	}
	resolvedStart, info, notInInventory, err := resolveStartRelInRoot(osRoot, opener, startRel)
	if err != nil {
		if notInInventory {
			return discovery{start: startRel}, nil
		}
		return discovery{
			start: startRel, incomplete: true, reasons: []IncompleteReason{discoveryReason(err)},
			errors: []DeclarationFileError{{Path: startRel, State: DeclarationStateError, Error: failureText(err)}},
		}, nil
	}
	startRel = resolvedStart
	if !info.IsDir() {
		if isIndexableFile(info) {
			if startRel != "." && fs.ValidPath(startRel) && admit.file(startRel) {
				return discovery{start: startRel, files: []DiscoveredFile{{
					Path:        startRel,
					RevisionKey: FormatRevisionKey(info, stampOf(info)),
				}}}, nil
			}
		}
		return discovery{start: startRel}, nil
	}
	if startRel != "." && !admit.directory(startRel) {
		return discovery{start: startRel}, nil
	}
	if startRel == "." && !admit.inBounds(".") {
		return discovery{start: startRel}, nil
	}

	var (
		found  = discovery{start: startRel}
		stack  = []string{startRel}
		policy = admit.policy()
	)
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return discovery{start: startRel}, err
		}
		dirRel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		dirFile, openErr := openDirectoryInRoot(osRoot, opener, dirRel)
		if openErr != nil {
			found.incomplete = true
			found.reasons = appendUniqueReason(found.reasons, discoveryReason(openErr))
			found.errors = append(found.errors, DeclarationFileError{Path: dirRel, State: DeclarationStateError, Error: failureText(openErr)})
			continue
		}
		entries, readErr := dirFile.ReadDir(-1)
		_ = dirFile.Close()
		if readErr != nil {
			found.incomplete = true
			found.reasons = appendUniqueReason(found.reasons, discoveryReason(readErr))
			found.errors = append(found.errors, DeclarationFileError{Path: dirRel, State: DeclarationStateError, Error: failureText(readErr)})
			continue
		}

		for _, d := range entries {
			if err := ctx.Err(); err != nil {
				return discovery{start: startRel}, err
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
				if !admit.directory(childRel) {
					if policy.directory(childRel) {
						found.skipped = true
					}
					continue
				}
				stack = append(stack, childRel)
				continue
			}
			if !admit.file(childRel) {
				if policy.file(childRel) {
					found.skipped = true
				}
				continue
			}
			// On a cold scan of an empty store, defer per-file Lstat to the parallel
			// scanOneFile workers (which still enforce Lstat, non-symlink, Open, and
			// SameFile checks) instead of performing N serial Lstats during discovery.
			if skipRegularLstat && d.Type().IsRegular() {
				found.files = append(found.files, DiscoveredFile{Path: childRel})
				continue
			}
			fi, infoErr := lstatInRoot(osRoot, opener, filepath.FromSlash(childRel))
			if infoErr != nil {
				if isPathNotInInventoryErr(infoErr) {
					continue
				}
				found.incomplete = true
				found.reasons = appendUniqueReason(found.reasons, discoveryReason(infoErr))
				found.errors = append(found.errors, DeclarationFileError{Path: childRel, State: DeclarationStateError, Error: failureText(infoErr)})
				continue
			}
			if !isIndexableFile(fi) {
				continue
			}
			found.files = append(found.files, DiscoveredFile{
				Path:        childRel,
				RevisionKey: FormatRevisionKey(fi, stampOf(fi)),
			})
		}
	}

	sort.Slice(found.files, func(i, j int) bool { return found.files[i].Path < found.files[j].Path })
	return found, nil
}
