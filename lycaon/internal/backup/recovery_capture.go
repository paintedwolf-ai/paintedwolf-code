package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/localdata"
)

func captureRecoveryDirectory(ctx context.Context, opts CreateOpts, destination string) (Manifest, RecoveryCaptureUsage, error) {
	var usage RecoveryCaptureUsage
	release := retainCaptureBodies(opts.ConfigDir)
	defer release()
	if err := os.Mkdir(destination, 0o700); err != nil {
		return Manifest{}, usage, err
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(destination)
		}
	}()
	if err := captureOpenDirectories(ctx, opts.ConfigDir, destination, &usage); err != nil {
		return Manifest{}, usage, err
	}
	storePath := filepath.Join(destination, storeRelPath)
	// The upgrade captures before any writer opens, so the store can be cloned.
	cloned := false
	var snapshotSHA string
	if opts.DBPath != "" {
		var err error
		if cloned, err = db.CloneSnapshot(ctx, opts.SQLDB, opts.DBPath, storePath); err != nil {
			return Manifest{}, usage, err
		}
	}
	if !cloned {
		var err error
		if opts.DBPath != "" {
			snapshotSHA, err = db.CopyQuiescentSnapshot(ctx, opts.SQLDB, opts.DBPath, storePath)
		} else {
			err = db.CreateSnapshot(ctx, opts.SQLDB, storePath)
		}
		if err != nil {
			return Manifest{}, usage, err
		}
	}
	source, err := db.OpenReadOnly(ctx, storePath)
	if err != nil {
		return Manifest{}, usage, err
	}
	shape, err := db.ShapeDigest(ctx, source)
	_ = source.Close()
	if err != nil {
		return Manifest{}, usage, err
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	manifest := Manifest{FormatVersion: FormatVersion, AppVersion: opts.AppVersion, SchemaUserVersion: opts.SchemaUserVersion, SchemaShapeDigest: shape, CreatedAt: now.UTC().Format(time.RFC3339Nano), ReplaceRelPaths: localdata.BackupRelPaths(), ReplaceRelDirs: localdata.BackupRelDirs()}
	files := map[string]archiveSource{storeRelPath: {path: storePath, kind: fileKindRegular, mode: fileMode}}
	for _, rel := range manifest.ReplaceRelPaths {
		if rel == storeRelPath {
			continue
		}
		if _, ok := storableArchivePath(rel); !ok {
			return Manifest{}, usage, fmt.Errorf("%w: entry path cannot be stored: %q", ErrCaptureIncomplete, rel)
		}
		path := filepath.Join(opts.ConfigDir, filepath.FromSlash(rel))
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return Manifest{}, usage, err
		}
		if !info.Mode().IsRegular() {
			return Manifest{}, usage, fmt.Errorf("durable path is not a regular file: %s", rel)
		}
		files[rel] = archiveSource{path: path, kind: fileKindRegular, mode: info.Mode().Perm()}
	}
	branches := branchCapture{all: true, roots: map[string]bool{}}
	for _, dir := range manifest.ReplaceRelDirs {
		base := opts.ConfigDir
		if capturedWhileOpen(dir) {
			base = destination
		}
		if err := collectDurableDir(ctx, base, dir, files, branches, math.MaxInt); err != nil {
			return Manifest{}, usage, err
		}
	}
	captured, err := db.OpenReadOnly(ctx, storePath)
	if err != nil {
		return Manifest{}, usage, err
	}
	referenceErr := validateArchiveReferences(ctx, captured, files, branches.names(), placedOnDevice(opts.ConfigDir))
	if err := errors.Join(referenceErr, captured.Close()); err != nil {
		return Manifest{}, usage, err
	}
	manifest.RetainedBranchTrees = branches.names()
	if err := prepareRecoveryRetainedDirs(destination, manifest.RetainedBranchTrees, files); err != nil {
		return Manifest{}, usage, err
	}
	for rel, file := range files {
		dest, err := joinUnder(destination, rel)
		if err != nil {
			return Manifest{}, usage, fmt.Errorf("%w: %w", ErrCaptureIncomplete, err)
		}
		if rel != storeRelPath && file.path != dest {
			shared, err := copySnapshotSource(ctx, opts.ConfigDir, rel, file, dest)
			if err != nil {
				return Manifest{}, usage, err
			}
			if err := usage.addFile(dest, shared); err != nil {
				return Manifest{}, usage, err
			}
		}
		var sum string
		var size int64
		if rel == storeRelPath && snapshotSHA != "" {
			// fseffect already verifies the published copy against its stream hash.
			info, err := os.Stat(dest)
			if err != nil {
				return Manifest{}, usage, err
			}
			sum, size = snapshotSHA, info.Size()
		} else {
			var err error
			sum, size, err = sourceDigest(ctx, archiveSource{path: dest, kind: fileKindRegular})
			if err != nil {
				return Manifest{}, usage, err
			}
		}
		if rel == storeRelPath {
			usage.DatabaseBytes = size
		}
		manifest.Files = append(manifest.Files, FileEntry{RelPath: rel, Kind: file.kind, Mode: uint32(file.mode.Perm()), Size: size, SHA256: sum})
		if err := syncDirectoryTree(destination, filepath.Dir(dest)); err != nil {
			return Manifest{}, usage, err
		}
	}
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].RelPath < manifest.Files[j].RelPath })
	sizes := make(map[string]uint64, len(manifest.Files))
	for _, entry := range manifest.Files {
		if entry.Size < 0 {
			return Manifest{}, usage, fmt.Errorf("invalid captured file size")
		}
		sizes[entry.RelPath] = uint64(entry.Size)
	}
	if err := validateManifestEntries(manifest, localdata.BackupRelPaths(), localdata.BackupRelDirs(), sizes); err != nil {
		return Manifest{}, usage, err
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Manifest{}, usage, err
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{Location: fseffect.PathLocation(filepath.Join(destination, manifestEntryName)), Source: strings.NewReader(string(raw)), Mode: fileMode}); err != nil {
		return Manifest{}, usage, err
	}
	if err := syncDirectoryTree(filepath.Dir(destination), destination); err != nil {
		return Manifest{}, usage, err
	}
	complete = true
	return manifest, usage, nil
}

func prepareRecoveryRetainedDirs(destination string, trees []string, files map[string]archiveSource) error {
	requiredDirs, err := requiredRetainedDirs(trees, func(rel string) (string, bool) {
		src, ok := files[rel]
		return src.path, ok && src.kind == fileKindRegular
	})
	if err != nil {
		return err
	}
	for _, root := range requiredDirs {
		dir := filepath.Join(destination, filepath.FromSlash(root))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := syncDirectoryTree(destination, dir); err != nil {
			return err
		}
	}
	return nil
}
