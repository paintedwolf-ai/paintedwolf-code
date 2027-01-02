package workspacebaseline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/contextio"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceobservation"
)

// resolveLargeFileSHA256 returns the SHA-256 of a regular file over
// MaxContentBytes without pinning its bytes in the blob store. It reuses a
// verified digest from the observation index when identity, size, mode, and
// modification time match, and streams the file otherwise.
func resolveLargeFileSHA256(ctx context.Context, obsReader *sourceobservation.Reader, file CaptureFile, onStream func(string)) (string, error) {
	if sha, ok := reuseObservedSHA256(ctx, obsReader, file); ok {
		return sha, nil
	}
	if onStream != nil {
		onStream(file.Abs)
	}
	return streamBaselineFileSHA256(ctx, file.Abs, file.Info)
}

func reuseObservedSHA256(ctx context.Context, obsReader *sourceobservation.Reader, file CaptureFile) (string, bool) {
	if obsReader == nil || file.RootPath == "" || file.Info == nil {
		return "", false
	}
	rootPath := fspath.CanonicalPath(file.RootPath)
	obs, ok, err := obsReader.Get(ctx, rootPath, file.ScopeRel)
	if err != nil || !ok || obs.SHA256 == "" {
		return "", false
	}
	if obs.Size != file.Info.Size() || obs.Mode != int64(file.Info.Mode()) || obs.ModifiedNS != file.Info.ModTime().UnixNano() {
		return "", false
	}
	if obs.Settled.Known {
		if fspath.ObserveFile(file.Info) == obs.Settled {
			return obs.SHA256, true
		}
		projInfo, err := os.Lstat(filepath.Join(rootPath, filepath.FromSlash(file.ScopeRel)))
		if err != nil || fspath.ObserveFile(projInfo) != obs.Settled {
			return "", false
		}
	}
	return obs.SHA256, true
}

func streamBaselineFileSHA256(ctx context.Context, abs string, before os.FileInfo) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fh, err := os.Open(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", sourceblob.ErrFileChanged
		}
		return "", err
	}
	defer func() { _ = fh.Close() }()
	opened, err := fh.Stat()
	if err != nil {
		return "", err
	}
	if !opened.Mode().IsRegular() || !sameBaselineFile(before, opened) {
		return "", sourceblob.ErrFileChanged
	}
	h := sha256.New()
	n, err := io.Copy(h, contextio.Reader{Context: ctx, Source: fh})
	if err != nil {
		return "", err
	}
	afterOpen, err := fh.Stat()
	if err != nil {
		return "", err
	}
	afterPath, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", sourceblob.ErrFileChanged
		}
		return "", err
	}
	if n != before.Size() || !sameBaselineFile(before, afterOpen) || !sameBaselineFile(afterOpen, afterPath) {
		return "", sourceblob.ErrFileChanged
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sameBaselineFile(left, right os.FileInfo) bool {
	if left == nil || right == nil || !os.SameFile(left, right) ||
		left.Size() != right.Size() || left.Mode() != right.Mode() ||
		!left.ModTime().Equal(right.ModTime()) {
		return false
	}
	leftObs, rightObs := fspath.ObserveFile(left), fspath.ObserveFile(right)
	return !leftObs.Known || !rightObs.Known || leftObs == rightObs
}
