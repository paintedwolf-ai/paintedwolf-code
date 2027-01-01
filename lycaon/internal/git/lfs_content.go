package git

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// maxLFSPointerBytes is the size below which Git LFS reads a file as a pointer.
const maxLFSPointerBytes = 1024

// ReasonLFSContentMissing refuses a restore that Git LFS would have to download.
const ReasonLFSContentMissing = "lfs_content_missing"

var lfsVersionMarker = regexp.MustCompile(`(?m)(?:^\[lfs\]\n)?^\trepositoryformatversion = 0\n`)

var lfsPointer = regexp.MustCompile(`\Aversion https://[^\n]+\n(?:[^\n]+\n)*?oid sha256:([0-9a-f]{64})\n`)

// checkLFSContent refuses stored files whose Git LFS content is not in the
// repository's own storage: Git would have to download it.
func checkLFSContent(ctx context.Context, top string, source gitexec.Opts, paths []string) error {
	var managed []string
	for _, attributes := range []gitexec.Opts{hermeticOpts(0), source} {
		found, err := lfsPaths(ctx, top, attributes, paths)
		if err != nil {
			return err
		}
		managed = append(managed, found...)
	}
	if managed = uniquePaths(managed); len(managed) == 0 {
		return nil
	}
	entries, err := readIndexFiles(ctx, top, source, managed)
	if err != nil {
		return err
	}
	storage, err := lfsStorage(ctx, top)
	if err != nil {
		return err
	}
	var missing []string
	for _, path := range managed {
		stored, err := readOperationBlob(ctx, top, entries[operationIndexKey{path: path}])
		if err != nil {
			return err
		}
		pointer := lfsPointer.FindSubmatch(stored.Bytes)
		if stored.Size >= maxLFSPointerBytes || pointer == nil {
			continue
		}
		oid := string(pointer[1])
		content, err := readRestoreContent(filepath.Join(storage, "objects", oid[:2], oid[2:4], oid))
		if err != nil {
			return err
		}
		if content.SHA256 != oid {
			missing = append(missing, path)
		}
	}
	if len(missing) > 0 {
		return operationRefusal(ReasonLFSContentMissing, missing...)
	}
	return nil
}

// lfsStorage is the folder Git LFS keeps downloaded content in.
func lfsStorage(ctx context.Context, top string) (string, error) {
	repo, ok := gitrepo.Discover(top)
	if !ok {
		return "", ErrNotRepository
	}
	out, err := restoreGit(ctx, top, hermeticOpts(0), "config", "--default", "lfs", "--get", "lfs.storage")
	if err != nil {
		return "", err
	}
	storage := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(storage) {
		storage = filepath.Join(repo.CommonDir, storage)
	}
	return storage, nil
}
