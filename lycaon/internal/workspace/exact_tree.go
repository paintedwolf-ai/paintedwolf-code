package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// ErrCopySourceChanged reports that a source entry no longer matches the plan
// captured before copying began.
var ErrCopySourceChanged = errors.New("draft workspace changed while it was staged")

var writeTreeXattrs = adapter.WritePathXattrs

// CopyTreeRecorder receives callbacks as CopyTreeExact writes entries into
// destination. When TempName is non-empty, each regular file is written under
// TempName in its parent directory and atomically renamed to its planned name
// once its contents and permissions are complete.
type CopyTreeRecorder struct {
	TempName      string
	OnRootCreated func(stageID string) error
	OnDir         func(rel string) error
	OnSymlink     func(rel, target string) error
	OnFileCreated func(rel string) error
	AfterChunk    func(rel string, written int64) error
}

// PlanTreeExact walks source once in sorted order and captures every entry's
// kind, permissions, symlink target, or file size and SHA-256, along with the
// root directory permissions and the TreeSHA256 digest of source.
func PlanTreeExact(ctx context.Context, source string) ([]fseffect.TreeEntry, os.FileMode, string, error) {
	sourceRoot, err := os.OpenRoot(source)
	if err != nil {
		return nil, 0, "", err
	}
	defer func() { _ = sourceRoot.Close() }()
	rootInfo, err := sourceRoot.Stat(".")
	if err != nil {
		return nil, 0, "", err
	}
	rootXattrs, err := adapter.ReadPortableXattrs(source, rootInfo.Mode())
	if err != nil {
		return nil, 0, "", err
	}
	digest := NewTreeDigest(rootInfo, xattrDigest(rootXattrs))
	var entries []fseffect.TreeEntry
	err = sandbox.SurveyWalk(ctx, source, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		info, infoErr := entry.DirEntry.Info()
		if infoErr != nil {
			return sandbox.SurveyContinue, infoErr
		}
		planned, planErr := snapshotTreeEntry(sourceRoot, entry.Rel, info, digest)
		if planErr != nil {
			return sandbox.SurveyContinue, planErr
		}
		entries = append(entries, planned)
		return sandbox.SurveyContinue, nil
	})
	if err != nil {
		return nil, 0, "", err
	}
	return entries, rootInfo.Mode().Perm(), digest.Sum(), nil
}

func snapshotTreeEntry(root *os.Root, slashRel string, info os.FileInfo, digest *TreeDigest) (fseffect.TreeEntry, error) {
	rel := filepath.FromSlash(slashRel)
	perm := info.Mode().Perm()
	xattrs, err := adapter.ReadPortableXattrs(filepath.Join(root.Name(), rel), info.Mode())
	if err != nil {
		return fseffect.TreeEntry{}, err
	}
	xSum := xattrDigest(xattrs)
	switch {
	case info.IsDir():
		digest.AddDir(slashRel, info, xSum)
		return fseffect.TreeEntry{Rel: slashRel, Kind: "dir", Mode: perm, XattrSHA256: xSum}, nil
	case info.Mode()&os.ModeSymlink != 0:
		target, err := root.Readlink(rel)
		if err != nil {
			return fseffect.TreeEntry{}, err
		}
		digest.AddSymlink(slashRel, info, target, xSum)
		return fseffect.TreeEntry{Rel: slashRel, Kind: "symlink", Target: target, XattrSHA256: xSum}, nil
	case info.Mode().IsRegular():
		f, err := root.Open(rel)
		if err != nil {
			return fseffect.TreeEntry{}, err
		}
		defer func() { _ = f.Close() }()
		sum, size, err := digest.AddFile(slashRel, info, f, xSum)
		if err != nil {
			return fseffect.TreeEntry{}, err
		}
		return fseffect.TreeEntry{Rel: slashRel, Kind: "file", Mode: perm, SHA256: sum, Size: size, XattrSHA256: xSum}, nil
	default:
		return fseffect.TreeEntry{}, fmt.Errorf("unsupported file type: %s", rel)
	}
}

// CopyTreeExact copies exactly the planned entries from source into a new
// destination, notifying rec (when non-nil) as entries are written. An empty
// plan copies no entries. If any source entry differs from plan, it stops
// immediately with ErrCopySourceChanged. On error it leaves destination in
// place rather than removing files that may have appeared there.
func CopyTreeExact(
	ctx context.Context,
	source, destination string,
	plan []fseffect.TreeEntry,
	rootMode os.FileMode,
	rec *CopyTreeRecorder,
) error {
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
	return copyPlannedTreeExact(ctx, sourceRoot, destinationRoot, plan, rootMode, rec)
}

func copyPlannedTreeExact(
	ctx context.Context,
	source, destination *os.Root,
	plan []fseffect.TreeEntry,
	rootMode os.FileMode,
	rec *CopyTreeRecorder,
) error {
	rootInfo, err := source.Stat(".")
	if err != nil {
		return err
	}
	rootXattrs, err := adapter.ReadPortableXattrs(source.Name(), rootInfo.Mode())
	if err != nil {
		return err
	}
	type directoryMode struct {
		path   string
		mode   os.FileMode
		xattrs map[string][]byte
	}
	directories := []directoryMode{{path: ".", mode: rootMode, xattrs: rootXattrs}}
	for _, entry := range plan {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel := filepath.FromSlash(entry.Rel)
		switch entry.Kind {
		case "dir":
			info, err := source.Lstat(rel)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return ErrCopySourceChanged
				}
				return err
			}
			if !info.IsDir() {
				return ErrCopySourceChanged
			}
			xattrs, err := adapter.ReadPortableXattrs(filepath.Join(source.Name(), rel), info.Mode())
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return ErrCopySourceChanged
				}
				return err
			}
			if xattrDigest(xattrs) != entry.XattrSHA256 {
				return ErrCopySourceChanged
			}
			if err := destination.Mkdir(rel, 0o700); err != nil {
				return err
			}
			if rec != nil && rec.OnDir != nil {
				if err := rec.OnDir(entry.Rel); err != nil {
					return err
				}
			}
			directories = append(directories, directoryMode{path: rel, mode: entry.Mode, xattrs: xattrs})
		case "symlink":
			info, err := source.Lstat(rel)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return ErrCopySourceChanged
				}
				return err
			}
			if info.Mode()&os.ModeSymlink == 0 {
				return ErrCopySourceChanged
			}
			link, err := source.Readlink(rel)
			if err != nil {
				return err
			}
			if link != entry.Target {
				return ErrCopySourceChanged
			}
			xattrs, err := adapter.ReadPortableXattrs(filepath.Join(source.Name(), rel), info.Mode())
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return ErrCopySourceChanged
				}
				return err
			}
			if xattrDigest(xattrs) != entry.XattrSHA256 {
				return ErrCopySourceChanged
			}
			if err := destination.Symlink(entry.Target, rel); err != nil {
				return err
			}
			if err := writeTreeXattrs(filepath.Join(destination.Name(), rel), xattrs); err != nil {
				return fmt.Errorf("preserve extended attributes for %s: %w", entry.Rel, err)
			}
			if rec != nil && rec.OnSymlink != nil {
				if err := rec.OnSymlink(entry.Rel, entry.Target); err != nil {
					return err
				}
			}
		case "file":
			if err := copyPlannedRegularFile(ctx, source, destination, rel, entry, rec); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported planned entry kind %q for %s", entry.Kind, entry.Rel)
		}
	}
	// Apply directory extended attributes and modes after their children are written.
	for i := len(directories) - 1; i >= 0; i-- {
		if err := writeTreeXattrs(filepath.Join(destination.Name(), directories[i].path), directories[i].xattrs); err != nil {
			return fmt.Errorf("preserve extended attributes for %s: %w", filepath.ToSlash(directories[i].path), err)
		}
		if err := destination.Chmod(directories[i].path, directories[i].mode); err != nil {
			return err
		}
	}
	return nil
}

func copyPlannedRegularFile(
	ctx context.Context,
	source, destination *os.Root,
	rel string,
	entry fseffect.TreeEntry,
	rec *CopyTreeRecorder,
) error {
	info, err := source.Lstat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrCopySourceChanged
		}
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != entry.Size {
		return ErrCopySourceChanged
	}
	xattrs, err := adapter.ReadPortableXattrs(filepath.Join(source.Name(), rel), info.Mode())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrCopySourceChanged
		}
		return err
	}
	if xattrDigest(xattrs) != entry.XattrSHA256 {
		return ErrCopySourceChanged
	}
	input, err := source.Open(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrCopySourceChanged
		}
		return err
	}
	defer func() { _ = input.Close() }()
	writeRel := rel
	if rec != nil && rec.TempName != "" {
		dir := filepath.Dir(rel)
		if dir == "." {
			writeRel = rec.TempName
		} else {
			writeRel = filepath.Join(dir, rec.TempName)
		}
	}
	output, err := destination.OpenFile(writeRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if rec != nil && rec.OnFileCreated != nil {
		if err := rec.OnFileCreated(entry.Rel); err != nil {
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
			if written+int64(n) > entry.Size {
				_ = output.Truncate(0)
				_ = output.Close()
				return ErrCopySourceChanged
			}
			if _, writeErr := output.Write(buf[:n]); writeErr != nil {
				_ = output.Close()
				return writeErr
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
			if rec != nil && rec.AfterChunk != nil {
				if err := rec.AfterChunk(entry.Rel, written); err != nil {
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
	if written != entry.Size || hex.EncodeToString(hasher.Sum(nil)) != entry.SHA256 {
		_ = output.Truncate(0)
		_ = output.Close()
		return ErrCopySourceChanged
	}
	if err := output.Close(); err != nil {
		return err
	}
	if err := writeTreeXattrs(filepath.Join(destination.Name(), writeRel), xattrs); err != nil {
		return fmt.Errorf("preserve extended attributes for %s: %w", entry.Rel, err)
	}
	if err := destination.Chmod(writeRel, entry.Mode); err != nil {
		return err
	}
	if writeRel != rel {
		return fseffect.RenameNoReplace(destination.Name(), writeRel, rel)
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
	return flushTree(ctx, root, handToDrive, fseffect.SyncDirectory)
}

func flushTree(ctx context.Context, root *os.Root, flushEntry, flushRoot func(*os.Root, string) error) error {
	directories := []string{}
	err := sandbox.SurveyWalk(ctx, root.Name(), sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		rel := filepath.FromSlash(entry.Rel)
		switch {
		case entry.IsDir:
			directories = append(directories, rel)
			return sandbox.SurveyContinue, nil
		case entry.DirEntry.Type().IsRegular():
			return sandbox.SurveyContinue, flushEntry(root, rel)
		}
		// A symbolic link is stored with its folder.
		return sandbox.SurveyContinue, nil
	})
	if err != nil {
		return err
	}
	for _, rel := range slices.Backward(directories) {
		if err := flushEntry(root, rel); err != nil {
			return err
		}
	}
	return flushRoot(root, ".")
}

func handToDrive(root *os.Root, path string) error {
	file, err := root.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(fssync.Drive(file), file.Close())
}

// TreeDigest computes the same SHA-256 digest as TreeSHA256 while a caller
// walks a tree in SurveyWalk order, avoiding a second pass over the files.
type TreeDigest struct {
	h hash.Hash
}

// NewTreeDigest starts a tree digest with the root directory header.
func NewTreeDigest(rootInfo os.FileInfo, rootXattrSHA256 string) *TreeDigest {
	h := sha256.New()
	writeTreeEntryHeader(h, ".", rootInfo, rootXattrSHA256)
	return &TreeDigest{h: h}
}

func (d *TreeDigest) AddDir(rel string, info os.FileInfo, xattrSum string) {
	writeTreeEntryHeader(d.h, rel, info, xattrSum)
	_, _ = d.h.Write([]byte{0})
}

func (d *TreeDigest) AddSymlink(rel string, info os.FileInfo, target, xattrSum string) {
	writeTreeEntryHeader(d.h, rel, info, xattrSum)
	_, _ = io.WriteString(d.h, target)
	_, _ = d.h.Write([]byte{0})
}

func (d *TreeDigest) AddFile(rel string, info os.FileInfo, r io.Reader, xattrSum string) (string, int64, error) {
	writeTreeEntryHeader(d.h, rel, info, xattrSum)
	fileHash := sha256.New()
	n, err := io.Copy(io.MultiWriter(d.h, fileHash), r)
	if err != nil {
		return "", 0, err
	}
	_, _ = d.h.Write([]byte{0})
	return hex.EncodeToString(fileHash.Sum(nil)), n, nil
}

func (d *TreeDigest) Sum() string {
	return hex.EncodeToString(d.h.Sum(nil))
}

// TreeSHA256 hashes paths, types, permissions, extended attributes, symlink targets, and file bytes.
func TreeSHA256(ctx context.Context, root string) (string, error) {
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer func() { _ = rootDir.Close() }()
	rootInfo, err := rootDir.Stat(".")
	if err != nil {
		return "", err
	}
	rootXattrs, err := adapter.ReadPortableXattrs(root, rootInfo.Mode())
	if err != nil {
		return "", err
	}
	digest := NewTreeDigest(rootInfo, xattrDigest(rootXattrs))
	err = sandbox.SurveyWalk(ctx, root, sandbox.SurveyOptions{
		IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true,
	}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		rel := filepath.FromSlash(entry.Rel)
		info, err := entry.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyContinue, err
		}
		xattrs, err := adapter.ReadPortableXattrs(filepath.Join(root, rel), info.Mode())
		if err != nil {
			return sandbox.SurveyContinue, err
		}
		xSum := xattrDigest(xattrs)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := rootDir.Readlink(rel)
			if err != nil {
				return sandbox.SurveyContinue, err
			}
			digest.AddSymlink(rel, info, target, xSum)
		case info.Mode().IsRegular():
			file, err := rootDir.Open(rel)
			if err != nil {
				return sandbox.SurveyContinue, err
			}
			_, _, copyErr := digest.AddFile(rel, info, file, xSum)
			closeErr := file.Close()
			if copyErr != nil {
				return sandbox.SurveyContinue, copyErr
			}
			if closeErr != nil {
				return sandbox.SurveyContinue, closeErr
			}
		default:
			digest.AddDir(rel, info, xSum)
		}
		return sandbox.SurveyContinue, nil
	})
	if err != nil {
		return "", err
	}
	return digest.Sum(), nil
}

func writeTreeEntryHeader(w io.Writer, rel string, info os.FileInfo, xattrSum string) {
	if xattrSum == "" {
		_, _ = fmt.Fprintf(w, "%s\x00%s\x00%o\x00", filepath.ToSlash(rel), info.Mode().Type(), info.Mode().Perm())
		return
	}
	_, _ = fmt.Fprintf(w, "%s\x00%s\x00%o\x00xattr:%s\x00", filepath.ToSlash(rel), info.Mode().Type(), info.Mode().Perm(), xattrSum)
}

func xattrDigest(xattrs map[string][]byte) string {
	if len(xattrs) == 0 {
		return ""
	}
	names := make([]string, 0, len(xattrs))
	for name := range xattrs {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		val := xattrs[name]
		_, _ = fmt.Fprintf(h, "%d:%s\x00%d:", len(name), name, len(val))
		_, _ = h.Write(val)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
