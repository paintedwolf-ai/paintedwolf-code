package git

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

// folderAt reports a folder, not a link to one, at a repository path.
func folderAt(top, path string) bool {
	info, err := os.Lstat(filepath.Join(top, filepath.FromSlash(path)))
	return err == nil && info.IsDir()
}

type nestedGit struct {
	path string
	kind NestedGitKind
}

func (n nestedGit) refusal(folder string) error {
	return &OperationError{
		Reason:     RefusedFolderHoldsRepository,
		Paths:      []string{folder, n.path},
		NestedKind: n.kind,
	}
}

// folderFiles lists the files and links below a folder, and the first
// .git entry in it.
func folderFiles(top, folder string) (files []string, nested nestedGit, err error) {
	err = filepath.WalkDir(filepath.Join(top, filepath.FromSlash(folder)), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(top, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.Name() == ".git" {
			kind := NestedGitEntry
			switch {
			case entry.IsDir():
				kind = NestedGitDirectory
			case gitrepo.IsGitlinkFile(name):
				kind = NestedGitLink
			}
			nested = nestedGit{path: filepath.ToSlash(filepath.Dir(rel)), kind: kind}
			return filepath.SkipAll
		}
		if !entry.IsDir() {
			files = append(files, rel)
		}
		return nil
	})
	return files, nested, err
}

func folderRefusal(folder string, files int) error {
	return &OperationError{Reason: RefusedFolderHoldsManyFiles, Paths: []string{folder}, Files: files}
}

// appendFolder lists every file of the folder that stands where the source has
// a file. Git removes them all, whether it knows them or not.
func (r *restoreReview) appendFolder(top, prefix, folder string, scope restoreScope) error {
	files, nested, err := folderFiles(top, folder)
	if err != nil {
		return err
	}
	if nested.path != "" {
		return nested.refusal(folder)
	}
	if len(files) > DefaultGitRestoreMaxPaths {
		return folderRefusal(folder, len(files))
	}
	r.folders[folder] = files
	for _, path := range files {
		// A file that the index knows is a candidate of its own.
		if slices.Contains(scope.candidates, path) {
			continue
		}
		before, err := readOperationContent(top, filepath.FromSlash(path))
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(prefix, filepath.FromSlash(path))
		if err != nil {
			return err
		}
		r.appendChange(RestoreFile{Path: filepath.ToSlash(rel), Before: before})
	}
	return nil
}

// validateFolders refuses when a folder that is to go is gone or has other
// files than the review showed.
func (r *restoreReview) validateFolders() error {
	for folder, reviewed := range r.folders {
		if !folderAt(r.top, folder) {
			return operationRefusal(RefusedRepositoryChanged, folder)
		}
		files, nested, err := folderFiles(r.top, folder)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return operationRefusal(RefusedRepositoryChanged, folder)
		}
		if err != nil {
			return err
		}
		if nested.path != "" || !slices.Equal(files, reviewed) {
			return operationRefusal(RefusedRepositoryChanged, folder)
		}
	}
	return nil
}

// checkFolders refuses a source file that replaces a folder with more files
// than one restore may delete, or with a nested .git entry; naming fewer paths
// cannot help there.
func (s restoreScope) checkFolders(top string, differ map[string]bool) error {
	for _, path := range slices.Sorted(maps.Keys(s.stored)) {
		if !folderAt(top, path) {
			continue
		}
		below := 0
		for name := range differ {
			if strings.HasPrefix(name, path+"/") {
				below++
			}
		}
		if below <= DefaultGitRestoreMaxPaths {
			continue
		}
		files, nested, err := folderFiles(top, path)
		if err != nil {
			return err
		}
		if nested.path != "" {
			return nested.refusal(path)
		}
		if len(files) > DefaultGitRestoreMaxPaths {
			return folderRefusal(path, len(files))
		}
	}
	return nil
}

// readRestoreEntry reads one side of an index change. A submodule's entry is the
// commit it points to.
func readRestoreEntry(ctx context.Context, top string, entry operationIndexEntry) (RestoreContent, error) {
	if entry.mode.IsDir() {
		return RestoreContent{Exists: true, Mode: gitFileMode(entry.mode), ObjectID: entry.oid}, nil
	}
	return readOperationBlob(ctx, top, entry)
}
