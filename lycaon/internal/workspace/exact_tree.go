package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// CopyTreeRecorder receives callbacks as CopyTreeExactRecorded writes entries
// into destination, so callers can persist a host-owned record of complete and
// in-progress writes.
type CopyTreeRecorder struct {
	OnRootCreated func(stageID string) error
	OnDir         func(rel string) error
	OnSymlink     func(rel, target string) error
	OnFileStart   func(rel, fileID string, sourceSize int64) error
	AfterChunk    func(rel string, written int64) error
	OnFileDone    func(rel, sha256Hex string, size int64) error
}

// CopyTreeExact copies one complete tree without pruning or deleting the source.
// The destination must not exist.
func CopyTreeExact(ctx context.Context, source, destination string) error {
	return CopyTreeExactRecorded(ctx, source, destination, nil)
}

// CopyTreeExactRecorded copies one complete tree without pruning or deleting
// the source, notifying rec as entries are written. On error it leaves
// destination in place rather than removing files that may have appeared there.
func CopyTreeExactRecorded(ctx context.Context, source, destination string, rec *CopyTreeRecorder) error {
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("destination already exists: %s", destination)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Mkdir(destination, 0o700); err != nil {
		return err
	}
	if rec != nil && rec.OnRootCreated != nil {
		stageID, err := fspath.EntryIdentity(destination)
		if err != nil {
			_ = os.Remove(destination)
			return err
		}
		if err := rec.OnRootCreated(stageID); err != nil {
			_ = os.Remove(destination)
			return err
		}
	}
	sourceRoot, err := os.OpenRoot(source)
	if err != nil {
		_ = os.Remove(destination)
		return err
	}
	defer func() { _ = sourceRoot.Close() }()
	destinationRoot, err := os.OpenRoot(destination)
	if err != nil {
		_ = os.Remove(destination)
		return err
	}
	defer func() { _ = destinationRoot.Close() }()
	return copyTreeExact(ctx, source, sourceRoot, destinationRoot, rec)
}

func copyTreeExact(ctx context.Context, sourcePath string, source, destination *os.Root, rec *CopyTreeRecorder) error {
	type directoryMode struct {
		path string
		mode os.FileMode
	}
	rootInfo, err := source.Stat(".")
	if err != nil {
		return err
	}
	directories := []directoryMode{{path: ".", mode: rootInfo.Mode().Perm()}}
	err = sandbox.SurveyWalk(ctx, sourcePath, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		rel := filepath.FromSlash(entry.Rel)
		info, err := entry.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyContinue, err
		}
		switch {
		case entry.IsDir:
			if err := destination.Mkdir(rel, 0o700); err != nil {
				return sandbox.SurveyContinue, err
			}
			if rec != nil && rec.OnDir != nil {
				if err := rec.OnDir(entry.Rel); err != nil {
					return sandbox.SurveyContinue, err
				}
			}
			directories = append(directories, directoryMode{path: rel, mode: info.Mode().Perm()})
			return sandbox.SurveyContinue, nil
		case info.Mode()&os.ModeSymlink != 0:
			link, err := source.Readlink(rel)
			if err != nil {
				return sandbox.SurveyContinue, err
			}
			if err := destination.Symlink(link, rel); err != nil {
				return sandbox.SurveyContinue, err
			}
			if rec != nil && rec.OnSymlink != nil {
				return sandbox.SurveyContinue, rec.OnSymlink(entry.Rel, link)
			}
			return sandbox.SurveyContinue, nil
		case info.Mode().IsRegular():
			return sandbox.SurveyContinue, copyRegularFileExact(ctx, source, destination, rel, info.Mode().Perm(), info.Size(), rec)
		default:
			return sandbox.SurveyContinue, fmt.Errorf("unsupported file type: %s", rel)
		}
	})
	if err != nil {
		return err
	}
	// Apply directory modes after their children are written.
	for i := len(directories) - 1; i >= 0; i-- {
		if err := destination.Chmod(directories[i].path, directories[i].mode); err != nil {
			return err
		}
	}
	return nil
}

func copyRegularFileExact(
	ctx context.Context,
	source, destination *os.Root,
	path string,
	mode os.FileMode,
	size int64,
	rec *CopyTreeRecorder,
) error {
	input, err := source.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	output, err := destination.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	slashRel := filepath.ToSlash(path)
	if rec != nil && rec.OnFileStart != nil {
		fileID, idErr := fspath.FileIdentity(output)
		if idErr != nil {
			_ = output.Close()
			return idErr
		}
		if err := rec.OnFileStart(slashRel, fileID, size); err != nil {
			_ = output.Close()
			return err
		}
	}
	hasher := sha256.New()
	var written int64
	buf := make([]byte, 32*1024)
	for {
		n, readErr := input.Read(buf)
		if n > 0 {
			if _, writeErr := output.Write(buf[:n]); writeErr != nil {
				_ = output.Close()
				return writeErr
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
			if rec != nil && rec.AfterChunk != nil {
				if err := rec.AfterChunk(slashRel, written); err != nil {
					_ = output.Close()
					return err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			_ = output.Close()
			return readErr
		}
		if err := ctx.Err(); err != nil {
			_ = output.Close()
			return err
		}
	}
	if err := output.Close(); err != nil {
		return err
	}
	if err := destination.Chmod(path, mode); err != nil {
		return err
	}
	if rec != nil && rec.OnFileDone != nil {
		return rec.OnFileDone(slashRel, hex.EncodeToString(hasher.Sum(nil)), written)
	}
	return nil
}

// FlushTree makes a complete tree stable on its volume: every file, then every
// folder after its entries.
func FlushTree(ctx context.Context, path string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	directories := []string{}
	err = sandbox.SurveyWalk(ctx, path, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		rel := filepath.FromSlash(entry.Rel)
		switch {
		case entry.IsDir:
			directories = append(directories, rel)
			return sandbox.SurveyContinue, nil
		case entry.DirEntry.Type().IsRegular():
			return sandbox.SurveyContinue, handToDrive(root, rel)
		}
		// A symbolic link is stored with its folder.
		return sandbox.SurveyContinue, nil
	})
	if err != nil {
		return err
	}
	for _, rel := range slices.Backward(directories) {
		if err := handToDrive(root, rel); err != nil {
			return err
		}
	}
	return fseffect.SyncDirectory(root, ".")
}

func handToDrive(root *os.Root, path string) error {
	file, err := root.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(fssync.Drive(file), file.Close())
}

// TreeSHA256 hashes paths, types, permissions, symlink targets, and file bytes.
func TreeSHA256(ctx context.Context, root string) (string, error) {
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer func() { _ = rootDir.Close() }()
	h := sha256.New()
	rootInfo, err := rootDir.Stat(".")
	if err != nil {
		return "", err
	}
	writeTreeEntryHeader(h, ".", rootInfo)
	err = sandbox.SurveyWalk(ctx, root, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		rel := filepath.FromSlash(entry.Rel)
		info, err := entry.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyContinue, err
		}
		writeTreeEntryHeader(h, rel, info)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := rootDir.Readlink(rel)
			if err != nil {
				return sandbox.SurveyContinue, err
			}
			_, _ = io.WriteString(h, target)
		case info.Mode().IsRegular():
			file, err := rootDir.Open(rel)
			if err != nil {
				return sandbox.SurveyContinue, err
			}
			_, copyErr := io.Copy(h, file)
			closeErr := file.Close()
			if copyErr != nil {
				return sandbox.SurveyContinue, copyErr
			}
			if closeErr != nil {
				return sandbox.SurveyContinue, closeErr
			}
		}
		_, _ = h.Write([]byte{0})
		return sandbox.SurveyContinue, nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeTreeEntryHeader(w io.Writer, rel string, info os.FileInfo) {
	_, _ = fmt.Fprintf(w, "%s\x00%s\x00%o\x00", filepath.ToSlash(rel), info.Mode().Type(), info.Mode().Perm())
}
