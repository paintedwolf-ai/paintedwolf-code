package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"os"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/sourceblob"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// Index previews use stored blobs, without checkout filters or line-ending conversion.
func readRestoreTreeFile(ctx context.Context, dir, tree, path string) (RestoreContent, error) {
	entry, err := readRestoreTreeEntry(ctx, dir, tree, path)
	if err != nil || !entry.exists {
		return RestoreContent{}, err
	}
	return readRestoreObject(ctx, dir, hermeticOpts(0), entry, "blob")
}

// restoreTreeEntry is a file or link as a tree holds it.
type restoreTreeEntry struct {
	exists bool
	object string
	// mode is a Git file mode; see gitFileMode.
	mode os.FileMode
}

func readRestoreTreeEntry(ctx context.Context, dir, tree, path string) (restoreTreeEntry, error) {
	raw, err := restoreGit(ctx, dir, hermeticOpts(0), "--literal-pathspecs", "ls-tree", "-z", tree, "--", path)
	if err != nil || len(raw) == 0 {
		return restoreTreeEntry{}, err
	}
	meta, name, ok := strings.Cut(strings.TrimSuffix(string(raw), "\x00"), "\t")
	fields := strings.Fields(meta)
	if !ok || name != path || len(fields) != 3 || fields[1] != "blob" {
		return restoreTreeEntry{}, fmt.Errorf("restore target is not a regular file or symlink: %s", path)
	}
	mode, err := strconv.ParseUint(fields[0], 8, 32)
	if err != nil {
		return restoreTreeEntry{}, err
	}
	fileMode := os.FileMode(mode & 0o777)
	if mode&0o170000 == 0o120000 {
		fileMode |= os.ModeSymlink
	}
	return restoreTreeEntry{exists: true, object: fields[2], mode: gitFileMode(fileMode)}, nil
}

// readRestoreObject reads an entry's object in the form that conversion names.
func readRestoreObject(ctx context.Context, dir string, opts gitexec.Opts, entry restoreTreeEntry, conversion ...string) (RestoreContent, error) {
	writer := &restoreBlobCapture{hash: sha256.New()}
	args := append(append([]string{"--no-replace-objects", "cat-file"}, conversion...), entry.object)
	diagnostics, code, err := gitexec.RunTo(ctx, dir, args, opts, writer)
	if err != nil {
		return RestoreContent{}, err
	}
	if code != 0 {
		return RestoreContent{}, fmt.Errorf("prepare Git restore: %s", strings.TrimSpace(string(diagnostics)))
	}
	return RestoreContent{Exists: true, Mode: entry.mode, Bytes: writer.raw, Size: writer.size, SHA256: hex.EncodeToString(writer.hash.Sum(nil))}, nil
}

type restoreBlobCapture struct {
	hash hash.Hash
	raw  []byte
	size int64
}

func (w *restoreBlobCapture) Write(raw []byte) (int, error) {
	w.size += int64(len(raw))
	_, _ = w.hash.Write(raw)
	if w.size <= sourceblob.MaxRevisionContentBytes {
		w.raw = append(w.raw, raw...)
	} else {
		w.raw = nil
	}
	return len(raw), nil
}
