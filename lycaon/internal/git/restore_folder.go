package git

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Reasons for a folder that a restore may not replace.
const (
	ReasonFolderHoldsRepository = "folder_holds_repository"
	ReasonFolderHoldsManyFiles  = "folder_holds_many_files"
)

// folderAt reports a folder, not a link to one, at a repository path.
func folderAt(top, path string) bool {
	info, err := os.Lstat(filepath.Join(top, filepath.FromSlash(path)))
	return err == nil && info.IsDir()
}

// folderFiles lists the files and links below a folder, and the first
// repository in it. Git would delete that repository's history with the folder.
func folderFiles(top, folder string) (files []string, repository string, err error) {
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
			repository = filepath.ToSlash(filepath.Dir(rel))
			return filepath.SkipAll
		}
		if !entry.IsDir() {
			files = append(files, rel)
		}
		return nil
	})
	return files, repository, err
}

func folderRefusal(folder string, files int) error {
	return &OperationError{Reason: ReasonFolderHoldsManyFiles, Paths: []string{folder}, Files: files}
}

// appendFolder lists every file of the folder that stands where the source has
// a file. Git removes them all, whether it knows them or not.
func (r *restoreReview) appendFolder(top, prefix, folder string, scope restoreScope) error {
	files, repository, err := folderFiles(top, folder)
	if err != nil {
		return err
	}
	if repository != "" {
		return &OperationError{Reason: ReasonFolderHoldsRepository, Paths: []string{folder, repository}}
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

// validateFolders refuses when a folder that is to go has other files than the
// review showed.
func (r *restoreReview) validateFolders() error {
	for folder, reviewed := range r.folders {
		files, repository, err := folderFiles(r.top, folder)
		if err != nil {
			return err
		}
		if repository != "" || !slices.Equal(files, reviewed) {
			return operationRefusal("repository_changed_during_review", folder)
		}
	}
	return nil
}

// checkFolders refuses a source file that replaces more differing files than
// one restore may change; naming fewer paths cannot help there.
func (s restoreScope) checkFolders(top string, differ map[string]bool) error {
	for path := range s.stored {
		if !folderAt(top, path) {
			continue
		}
		below := 0
		for name := range differ {
			if strings.HasPrefix(name, path+"/") {
				below++
			}
		}
		if below > DefaultGitRestoreMaxPaths {
			return folderRefusal(path, below)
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
