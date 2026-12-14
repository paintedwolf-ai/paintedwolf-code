package search

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
)

// Explicit bounds for resumed candidate-page validation under incomplete watch
// coverage. Every dimension (bytes, file count, directory count, entries per
// directory, and resumed page count) is capped so CodeProgress stays bounded.
var (
	candidateRevalidateByteLimit  int64 = 2 << 20
	candidateRevalidateFileLimit        = 256
	candidateRevalidateDirLimit         = 64
	candidateRevalidateDirEntries       = 512
	candidateRevalidatePageLimit        = 16
)

type candidateCheckedFile struct {
	rootPath string
	rel      string
	digest   [32]byte
}

type candidateCheckedDir struct {
	rootPath string
	dir      string
	digest   [32]byte
	subdirs  []string
}

type candidateFinishedRoot struct {
	rootPath    string
	epoch       repochange.Epoch
	validatedAt time.Time
	watched     bool
}

// candidateCheckState is an immutable snapshot of prior pages and finished
// roots so CodeProgress remains safely copyable by value (e.g. caller checkpoints).
type candidateCheckState struct {
	finished []candidateFinishedRoot
	dirs     []candidateCheckedDir
	files    []candidateCheckedFile
	bytes    int64
	overflow bool
}

func appendCandidateBudgetIssue(report *ExecutorReport) {
	for _, issue := range report.Issues {
		if issue.Executor == ExecutorCode && issue.Reason == IssueSymbolBudget {
			return
		}
	}
	report.Issues = append(report.Issues, Issue{
		Executor: ExecutorCode,
		Reason:   IssueSymbolBudget,
		Limit:    int(candidateRevalidateByteLimit),
	})
}

func appendFinishedCandidateRoot(base *candidateCheckState, finished candidateFinishedRoot) *candidateCheckState {
	next := &candidateCheckState{}
	if base != nil {
		next.finished = append([]candidateFinishedRoot(nil), base.finished...)
		next.dirs = base.dirs
		next.files = base.files
		next.bytes = base.bytes
		next.overflow = base.overflow
	}
	next.finished = append(next.finished, finished)
	return next
}

func validateFinishedCandidateRoots(ctx context.Context, state *candidateCheckState) (changed, overflow bool, err error) {
	if state == nil {
		return false, false, nil
	}
	for _, fr := range state.finished {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		watch := repochange.Coverage(fr.rootPath)
		if repochange.CurrentEpoch(fr.rootPath) != fr.epoch {
			return true, false, nil
		}
		if fr.watched {
			if !watch.Complete {
				return true, false, nil
			}
			continue
		}
		if fr.validatedAt.IsZero() || time.Since(fr.validatedAt) > repochange.CoverageRevalidationInterval {
			return true, false, nil
		}
		rootChanged, rootOverflow, err := validateCandidateRootChecks(ctx, state, fr.rootPath)
		if err != nil {
			return false, false, err
		}
		if rootChanged {
			return true, false, nil
		}
		if rootOverflow {
			overflow = true
		}
	}
	return false, overflow, nil
}

func validateCandidateRootChecks(ctx context.Context, state *candidateCheckState, rootPath string) (changed, overflow bool, err error) {
	if state == nil {
		return false, false, nil
	}
	hasEntries := false
	for _, d := range state.dirs {
		if d.rootPath == rootPath {
			hasEntries = true
			break
		}
	}
	if !hasEntries {
		for _, f := range state.files {
			if f.rootPath == rootPath {
				hasEntries = true
				break
			}
		}
	}
	if !hasEntries {
		return false, state.overflow, nil
	}
	root, openErr := os.OpenRoot(rootPath)
	if openErr != nil {
		return true, false, nil
	}
	defer func() { _ = root.Close() }()
	for _, d := range state.dirs {
		if d.rootPath != rootPath {
			continue
		}
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		digest, _, over, dirErr := candidateRootDirDigest(root, d.dir)
		if dirErr != nil || over || digest != d.digest {
			return true, false, nil
		}
	}
	for _, f := range state.files {
		if f.rootPath != rootPath {
			continue
		}
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		digest, _, over, fileErr := candidateRootFileDigest(root, f.rel, candidateRevalidateByteLimit)
		if fileErr != nil || over || digest != f.digest {
			return true, false, nil
		}
	}
	return false, state.overflow, nil
}

type candidateCheckRecorder struct {
	base      *candidateCheckState
	rootPath  string
	root      *os.Root
	rootErr   bool
	active    bool
	dirty     bool
	seenDirs  map[string][]string
	dirs      []candidateCheckedDir
	files     []candidateCheckedFile
	dirCount  int
	fileCount int
	bytes     int64
	overflow  bool
}

func newCandidateCheckRecorder(base *candidateCheckState, rootPath string, active bool) *candidateCheckRecorder {
	r := &candidateCheckRecorder{base: base, rootPath: rootPath, active: active}
	if !active {
		return r
	}
	r.seenDirs = map[string][]string{}
	if base != nil {
		r.bytes = base.bytes
		r.overflow = base.overflow
		r.dirCount = len(base.dirs)
		r.fileCount = len(base.files)
		for _, d := range base.dirs {
			if d.rootPath == rootPath {
				r.seenDirs[d.dir] = d.subdirs
			}
		}
	}
	return r
}

func (r *candidateCheckRecorder) close() {
	if r.root != nil {
		_ = r.root.Close()
		r.root = nil
	}
}

func (r *candidateCheckRecorder) ensureRoot() *os.Root {
	if r.root != nil || r.rootErr {
		return r.root
	}
	root, err := os.OpenRoot(r.rootPath)
	if err != nil {
		r.rootErr = true
		r.overflow = true
		r.dirty = true
		return nil
	}
	r.root = root
	return r.root
}

func (r *candidateCheckRecorder) recordEntry(rel string, inScope, scanned bool, outcome codeFileOutcome) {
	if !r.active || r.overflow {
		return
	}
	r.recordAncestorsAndPrecedingDirs(rel)
	if !inScope || r.overflow {
		return
	}
	if r.fileCount >= candidateRevalidateFileLimit {
		r.overflow = true
		r.dirty = true
		return
	}
	remaining := candidateRevalidateByteLimit - r.bytes
	if remaining <= 0 {
		r.overflow = true
		r.dirty = true
		return
	}
	if scanned {
		if !outcome.hasDigest || outcome.digestSize > remaining {
			r.overflow = true
			r.dirty = true
			return
		}
		r.bytes += outcome.digestSize
		r.fileCount++
		r.files = append(r.files, candidateCheckedFile{rootPath: r.rootPath, rel: rel, digest: outcome.digest})
		r.dirty = true
		return
	}
	root := r.ensureRoot()
	if root == nil {
		return
	}
	digest, n, over, err := candidateRootFileDigest(root, rel, remaining)
	if err != nil || over {
		r.overflow = true
		r.dirty = true
		return
	}
	r.bytes += n
	r.fileCount++
	r.files = append(r.files, candidateCheckedFile{rootPath: r.rootPath, rel: rel, digest: digest})
	r.dirty = true
}

func (r *candidateCheckRecorder) recordAncestorsAndPrecedingDirs(rel string) {
	dir := path.Dir(rel)
	ancestors := []string{"."}
	if dir != "." && dir != "" {
		parts := strings.Split(dir, "/")
		for i := range parts {
			ancestors = append(ancestors, strings.Join(parts[:i+1], "/"))
		}
	}
	for _, anc := range ancestors {
		r.recordDir(anc, rel)
		if r.overflow {
			return
		}
	}
}

func (r *candidateCheckRecorder) recordDir(dir, cursor string) {
	if r.overflow {
		return
	}
	subdirs, seen := r.seenDirs[dir]
	if !seen {
		if r.dirCount >= candidateRevalidateDirLimit {
			r.overflow = true
			r.dirty = true
			return
		}
		root := r.ensureRoot()
		if root == nil {
			return
		}
		digest, foundSubdirs, over, err := candidateRootDirDigest(root, dir)
		if err != nil || over {
			r.overflow = true
			r.dirty = true
			return
		}
		subdirs = foundSubdirs
		r.seenDirs[dir] = subdirs
		r.dirCount++
		r.dirs = append(r.dirs, candidateCheckedDir{rootPath: r.rootPath, dir: dir, digest: digest, subdirs: subdirs})
		r.dirty = true
	}
	for _, sub := range subdirs {
		subRel := sub
		if dir != "." {
			subRel = dir + "/" + sub
		}
		if subRel <= cursor {
			r.recordDir(subRel, cursor)
			if r.overflow {
				return
			}
		}
	}
}

func (r *candidateCheckRecorder) snapshot() *candidateCheckState {
	next := &candidateCheckState{bytes: r.bytes, overflow: r.overflow}
	if r.base != nil {
		next.finished = r.base.finished
		next.dirs = append(append([]candidateCheckedDir(nil), r.base.dirs...), r.dirs...)
		next.files = append(append([]candidateCheckedFile(nil), r.base.files...), r.files...)
	} else {
		next.dirs = r.dirs
		next.files = r.files
	}
	return next
}

func candidateRootDirDigest(root *os.Root, dir string) (sum [32]byte, subdirs []string, over bool, err error) {
	f, err := root.Open(filepath.FromSlash(dir))
	if err != nil {
		return [32]byte{}, nil, false, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(candidateRevalidateDirEntries + 1)
	if err != nil && err != io.EOF {
		return [32]byte{}, nil, false, err
	}
	if len(entries) > candidateRevalidateDirEntries {
		return [32]byte{}, nil, true, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	h := sha256.New()
	var modeBuf [4]byte
	for _, entry := range entries {
		name := entry.Name()
		_, _ = h.Write([]byte(name))
		_, _ = h.Write([]byte{0})
		binary.LittleEndian.PutUint32(modeBuf[:], uint32(entry.Type()))
		_, _ = h.Write(modeBuf[:])
		_, _ = h.Write([]byte{'\n'})
		if entry.IsDir() {
			subdirs = append(subdirs, name)
		}
	}
	h.Sum(sum[:0])
	return sum, subdirs, false, nil
}

func candidateRootFileDigest(root *os.Root, rel string, limit int64) (sum [32]byte, size int64, over bool, err error) {
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return [32]byte{}, 0, false, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	if err != nil {
		return [32]byte{}, 0, false, err
	}
	if n > limit {
		return [32]byte{}, n, true, nil
	}
	h.Sum(sum[:0])
	return sum, n, false, nil
}
