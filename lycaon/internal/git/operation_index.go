package git

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/sourceblob"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

type operationIndexKey struct {
	path  string
	stage int
}
type operationIndexEntry struct {
	oid  string
	mode os.FileMode
}
type operationIndex map[operationIndexKey]operationIndexEntry

// IndexBlobOID returns the stage-0 blob OID recorded in projectDir's index for repoRelPath.
// An unindexed path returns ("", nil).
func (m *Manager) IndexBlobOID(ctx context.Context, projectDir, repoRelPath string) (string, error) {
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return "", err
	}
	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return "", err
	}
	clean := strings.TrimPrefix(filepath.ToSlash(repoRelPath), "/")
	if clean == "" || clean == "." {
		return "", fmt.Errorf("repository-relative path is required")
	}
	entries, err := readOperationIndex(ctx, repo.Root, hermeticOpts(0), clean)
	if err != nil {
		return "", err
	}
	if entry, ok := entries[operationIndexKey{path: clean, stage: 0}]; ok {
		return entry.oid, nil
	}
	return "", nil
}

// ErrUnsafeGitStorage is returned when a repository's index or loose object
// storage contains a symlink or non-regular entry that escapes held-root
// confinement. Callers must fail closed rather than falling back to git.
var ErrUnsafeGitStorage = errors.New("git: unsafe repository storage path")

// maxFastOperationIndexBytes bounds the in-memory fast-path read of .git/index.
// Legitimate indexes larger than this budget decline the fast path (ok=false, err=nil)
// and fall back to bundled git ls-files instead of being rejected as unsafe.
const maxFastOperationIndexBytes int64 = 16 << 20

const maxOperationIndexEntries = 100000

// Conflict resolution replaces stages 1–3 with stage 0, even when file bytes match.
func readOperationIndex(ctx context.Context, dir string, opts gitexec.Opts, paths ...string) (operationIndex, error) {
	return readOperationIndexWithLimit(ctx, dir, opts, maxFastOperationIndexBytes, maxOperationIndexEntries, paths...)
}

func readOperationIndexWithLimit(ctx context.Context, dir string, opts gitexec.Opts, maxBytes int64, maxEntries int, paths ...string) (operationIndex, error) {
	if opts.IndexFile == "" && ctx.Err() == nil {
		if len(paths) == 0 {
			fast, ok, err := readOperationIndexFastWithLimit(dir, maxBytes)
			if err != nil {
				return nil, err
			}
			if ok {
				return fast, nil
			}
		} else if err := verifyRepoIndexConfinement(dir); err != nil {
			return nil, err
		}
	}
	entries := operationIndex{}
	args := append([]string{"--literal-pathspecs", "ls-files", "--stage", "-z", "--"}, paths...)
	err := gitexec.RunRecords(ctx, dir, args, opts, func(raw []byte) error {
		meta, path, ok := strings.Cut(string(raw), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || !validObjectID(fields[1]) {
			return fmt.Errorf("malformed Git index entry")
		}
		if _, err := parseRepoPath([]byte(path)); err != nil {
			return err
		}
		mode, err := strconv.ParseUint(fields[0], 8, 32)
		if err != nil {
			return err
		}
		stage, err := strconv.Atoi(fields[2])
		if err != nil || stage < 0 || stage > 3 {
			return fmt.Errorf("invalid Git index stage")
		}
		fileMode := indexModeToFileMode(uint32(mode))
		entries[operationIndexKey{path, stage}] = operationIndexEntry{fields[1], fileMode}
		if len(entries) > maxEntries {
			return operationRefusal("repository_entry_limit")
		}
		return nil
	})
	return entries, err
}

func indexModeToFileMode(mode uint32) os.FileMode {
	fileMode := os.FileMode(mode & 0o777)
	switch mode & 0o170000 {
	case 0o120000:
		fileMode |= os.ModeSymlink
	case 0o160000:
		fileMode |= os.ModeDir
	}
	return gitFileMode(fileMode)
}

// verifyRepoIndexConfinement performs a preflight check rejecting symlinked or
// non-regular index files before falling back to bundled git ls-files.
func verifyRepoIndexConfinement(dir string) error {
	repo, err := gitrepo.Discover(dir)
	if errors.Is(err, ErrNotRepository) {
		return nil
	}
	if err != nil {
		return err
	}
	gitRoot, err := os.OpenRoot(repo.GitDir)
	if err != nil {
		return fmt.Errorf("open git dir: %w", err)
	}
	defer func() { _ = gitRoot.Close() }()
	linfo, err := gitRoot.Lstat("index")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return fmt.Errorf("%w: index", ErrUnsafeGitStorage)
	}
	return nil
}

func readOperationIndexFastWithLimit(dir string, maxBytes int64) (operationIndex, bool, error) {
	repo, err := gitrepo.Discover(dir)
	if errors.Is(err, ErrNotRepository) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	gitRoot, err := os.OpenRoot(repo.GitDir)
	if err != nil {
		return nil, false, fmt.Errorf("open git dir: %w", err)
	}
	defer func() { _ = gitRoot.Close() }()
	linfo, err := gitRoot.Lstat("index")
	if os.IsNotExist(err) {
		if shared, sErr := filepath.Glob(filepath.Join(repo.GitDir, "sharedindex.*")); sErr != nil || len(shared) > 0 {
			return nil, false, nil
		}
		return operationIndex{}, true, nil
	}
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: index", ErrUnsafeGitStorage)
	}
	if maxBytes <= 0 {
		return nil, false, nil
	}
	if shared, err := filepath.Glob(filepath.Join(repo.GitDir, "sharedindex.*")); err != nil || len(shared) > 0 {
		return nil, false, nil
	}
	if linfo.Size() > maxBytes {
		return nil, false, nil
	}
	f, err := gitrepo.OpenFileIn(gitRoot, "index")
	if err != nil {
		if os.IsNotExist(err) {
			return operationIndex{}, true, nil
		}
		return nil, false, fmt.Errorf("%w: index", ErrUnsafeGitStorage)
	}
	defer func() { _ = f.Close() }()
	openedInfo, err := f.Stat()
	if err != nil || !os.SameFile(linfo, openedInfo) {
		return nil, false, fmt.Errorf("%w: index", ErrUnsafeGitStorage)
	}
	if openedInfo.Size() > maxBytes {
		return nil, false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return nil, false, nil
	}
	if len(raw) < 32 || string(raw[:4]) != "DIRC" {
		return nil, false, nil
	}
	version := binary.BigEndian.Uint32(raw[4:8])
	count := binary.BigEndian.Uint32(raw[8:12])
	if version != 2 || count > 100000 {
		return nil, false, nil
	}
	end := len(raw) - 20
	pos := 12
	entries := make(operationIndex, count)
	for i := uint32(0); i < count; i++ {
		if pos+62 > end {
			return nil, false, nil
		}
		mode := binary.BigEndian.Uint32(raw[pos+24 : pos+28])
		oid := hex.EncodeToString(raw[pos+40 : pos+60])
		flags := binary.BigEndian.Uint16(raw[pos+60 : pos+62])
		if flags&0x4000 != 0 {
			return nil, false, nil
		}
		nul := bytes.IndexByte(raw[pos+62:end], 0)
		if nul <= 0 {
			return nil, false, nil
		}
		if nameLen := int(flags & 0x0fff); nameLen < 0x0fff && nul != nameLen {
			return nil, false, nil
		}
		pathBytes := raw[pos+62 : pos+62+nul]
		if _, err := parseRepoPath(pathBytes); err != nil {
			return nil, false, nil
		}
		stage := int((flags >> 12) & 0x3)
		entries[operationIndexKey{string(pathBytes), stage}] = operationIndexEntry{oid, indexModeToFileMode(mode)}
		pos += (62 + nul + 8) &^ 7
	}
	return entries, pos <= end, nil
}

type cachedBlobContent struct {
	raw    []byte
	size   int64
	sha256 string
}

var operationBlobCache sync.Map // string -> cachedBlobContent

func readLooseGitObject(dir, oid string) (string, []byte, bool, error) {
	if !validObjectID(oid) {
		return "", nil, false, nil
	}
	repo, err := gitrepo.Discover(dir)
	if errors.Is(err, ErrNotRepository) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	commonRoot, err := os.OpenRoot(repo.CommonDir)
	if err != nil {
		return "", nil, false, fmt.Errorf("open git common dir: %w", err)
	}
	defer func() { _ = commonRoot.Close() }()
	shardRel := filepath.Join("objects", oid[:2])
	for _, dirRel := range []string{"objects", shardRel} {
		dirInfo, dErr := commonRoot.Lstat(dirRel)
		if os.IsNotExist(dErr) {
			return "", nil, false, nil
		}
		if dErr != nil {
			return "", nil, false, fmt.Errorf("%w: %s: %w", ErrUnsafeGitStorage, dirRel, dErr)
		}
		if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
			return "", nil, false, fmt.Errorf("%w: %s", ErrUnsafeGitStorage, dirRel)
		}
	}
	objRel := filepath.Join(shardRel, oid[2:])
	leafInfo, err := commonRoot.Lstat(objRel)
	if os.IsNotExist(err) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, fmt.Errorf("%w: %s: %w", ErrUnsafeGitStorage, objRel, err)
	}
	if leafInfo.Mode()&os.ModeSymlink != 0 || !leafInfo.Mode().IsRegular() {
		return "", nil, false, fmt.Errorf("%w: %s", ErrUnsafeGitStorage, objRel)
	}
	f, err := gitrepo.OpenFileIn(commonRoot, objRel)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, false, nil
		}
		return "", nil, false, fmt.Errorf("%w: %s: %w", ErrUnsafeGitStorage, objRel, err)
	}
	openedInfo, err := f.Stat()
	if err != nil || !os.SameFile(leafInfo, openedInfo) {
		_ = f.Close()
		return "", nil, false, fmt.Errorf("%w: %s", ErrUnsafeGitStorage, objRel)
	}
	zr, err := zlib.NewReader(f)
	if err != nil {
		_ = f.Close()
		return "", nil, false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(zr, sourceblob.MaxRevisionContentBytes+1024))
	_ = zr.Close()
	_ = f.Close()
	if err != nil || int64(len(raw)) > sourceblob.MaxRevisionContentBytes+512 {
		return "", nil, false, nil
	}
	headerBytes, body, found := bytes.Cut(raw, []byte{0})
	if !found {
		return "", nil, false, nil
	}
	kind, sizeStr, found := strings.Cut(string(headerBytes), " ")
	if !found {
		return "", nil, false, nil
	}
	size, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil || size != int64(len(body)) {
		return "", nil, false, nil
	}
	return kind, body, true, nil
}

func readOperationBlob(ctx context.Context, dir string, entry operationIndexEntry) (RestoreContent, error) {
	if entry.oid == "" {
		return RestoreContent{}, nil
	}
	if entry.mode.IsDir() {
		return RestoreContent{}, operationRefusal("submodule_change_unsupported")
	}
	if validObjectID(entry.oid) && ctx.Err() == nil {
		if cached, ok := operationBlobCache.Load(entry.oid); ok {
			b := cached.(cachedBlobContent)
			return RestoreContent{Exists: true, Mode: entry.mode, Bytes: b.raw, Size: b.size, SHA256: b.sha256}, nil
		}
		kind, body, ok, lErr := readLooseGitObject(dir, entry.oid)
		if lErr != nil {
			return RestoreContent{}, lErr
		}
		if ok && kind == "blob" {
			sum := sha256.Sum256(body)
			hexSum := hex.EncodeToString(sum[:])
			var stored []byte
			if int64(len(body)) <= sourceblob.MaxRevisionContentBytes {
				stored = body
			}
			if len(body) <= 65536 {
				operationBlobCache.Store(entry.oid, cachedBlobContent{raw: stored, size: int64(len(body)), sha256: hexSum})
			}
			return RestoreContent{Exists: true, Mode: entry.mode, Bytes: stored, Size: int64(len(body)), SHA256: hexSum}, nil
		}
	}
	writer := &restoreBlobCapture{hash: sha256.New()}
	out, code, err := gitexec.RunTo(ctx, dir, []string{"--no-replace-objects", "cat-file", "blob", "--end-of-options", entry.oid}, hermeticOpts(0), writer)
	if err != nil {
		return RestoreContent{}, err
	}
	if code != 0 {
		return RestoreContent{}, fmt.Errorf("read index blob: %s", out)
	}
	hexSum := hex.EncodeToString(writer.hash.Sum(nil))
	if validObjectID(entry.oid) && writer.size <= 65536 {
		operationBlobCache.Store(entry.oid, cachedBlobContent{raw: writer.raw, size: writer.size, sha256: hexSum})
	}
	return RestoreContent{Exists: true, Mode: entry.mode, Bytes: writer.raw, Size: writer.size, SHA256: hexSum}, nil
}

func diffOperationIndexPaths(before, after operationIndex) []string {
	var paths []string
	for key, entry := range before {
		if after[key] != entry {
			paths = append(paths, key.path)
		}
	}
	for key, entry := range after {
		if before[key] != entry {
			paths = append(paths, key.path)
		}
	}
	return paths
}

func (p *preparedOperation) prepareIndexFiles(ctx context.Context, scratch string, before, after operationIndex) error {
	paths := []string{}
	for key := range before {
		paths = append(paths, key.path)
	}
	for key := range after {
		paths = append(paths, key.path)
	}
	for _, path := range uniquePaths(paths) {
		for stage := 0; stage <= 3; stage++ {
			key := operationIndexKey{path, stage}
			if before[key] == after[key] {
				continue
			}
			old, err := p.indexContent(ctx, scratch, path, before[key])
			if err != nil {
				return err
			}
			next, err := p.indexContent(ctx, scratch, path, after[key])
			if err != nil {
				return err
			}
			if err := p.appendFile(RestoreFile{Path: path, IndexOnly: true, IndexStage: stage, Before: old, After: next}); err != nil {
				return err
			}
		}
	}
	p.expectedIndex = after
	return nil
}

func (p *preparedOperation) verifyIndex(ctx context.Context, root string) error {
	actual, err := readOperationIndex(ctx, root, hermeticOpts(0))
	if err != nil {
		return err
	}
	if len(actual) != len(p.expectedIndex) {
		return fmt.Errorf("index differs from reviewed Git result")
	}
	for key, entry := range p.expectedIndex {
		if actual[key] != entry {
			return fmt.Errorf("index differs from reviewed Git result: %s", key.path)
		}
	}
	return nil
}
