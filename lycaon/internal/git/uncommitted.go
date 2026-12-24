package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitexec"
)

// UncommittedWork is what a hard reset that also cleans would take away.
type UncommittedWork struct {
	// Files are the changed files present in the working tree. A nested
	// repository is not one: a discard leaves it alone.
	Files []UncommittedFile
	// Version differs once HEAD, the index or one of the files has changed.
	Version string
}

// UncommittedFile is one changed file. Path is Git's own bytes; see NamedPath.
type UncommittedFile struct {
	Path string
	Size int64
	// Unreadable is a file whose state could not be read.
	Unreadable bool
}

// UncommittedWork reads the working tree itself, never a cached status.
func (m *gitDiffStatusManager) UncommittedWork(ctx context.Context, projectDir string) (UncommittedWork, error) {
	var work UncommittedWork
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return work, err
	}
	var p commitStatusParser
	version := sha256.New()
	// A discard does not reach into a submodule, so only its commit counts.
	args := []string{"--no-optional-locks", "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all", "--ignore-submodules=dirty"}
	err = gitexec.RunRecords(ctx, dir, args, hermeticOpts(0), func(raw []byte) error {
		// Of the header only the commit matters: a fetch changes no work.
		if !strings.HasPrefix(string(raw), "# ") || strings.HasPrefix(string(raw), "# branch.oid ") {
			fmt.Fprintf(version, "%q\n", raw)
		}
		return p.record(raw)
	})
	if err != nil {
		return work, err
	}
	if err := p.complete(); err != nil {
		return work, err
	}
	for _, change := range p.out.Files {
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(change.Path)))
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			fmt.Fprintf(version, "%q absent\n", change.Path)
		case err != nil:
			fmt.Fprintf(version, "%q unreadable\n", change.Path)
			work.Files = append(work.Files, UncommittedFile{Path: change.Path, Unreadable: true})
		case info.IsDir():
		default:
			fmt.Fprintf(version, "%q %s %d %+v\n", change.Path, info.Mode(), info.ModTime().UnixNano(), fspath.ObserveFile(info))
			work.Files = append(work.Files, UncommittedFile{Path: change.Path, Size: info.Size()})
		}
	}
	work.Version = hex.EncodeToString(version.Sum(nil))
	return work, nil
}
