package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

// ReadHeadSHA reads the commit HEAD stands on without Git. A branch without
// commits gives ErrRefNotFound.
func ReadHeadSHA(projectDir string) (string, error) {
	repo, err := discoverRepo(projectDir)
	if err != nil {
		return "", err
	}
	_, oid, err := headFromFiles(repo)
	return oid, err
}

// headFromFiles reads the current branch and its commit. The branch is known even
// when the commit is not.
func headFromFiles(repo gitrepo.Repo) (branch, oid string, err error) {
	head, err := readHead(repo)
	if err != nil {
		return "", "", err
	}
	if ref, ok := headSymref(head); ok {
		branch = strings.TrimPrefix(ref, branchRefPrefix)
		if !FullReference(ref) {
			return branch, "", errors.New("HEAD names no reference")
		}
		oid, err = resolveRef(repo, ref)
		return branch, oid, err
	}
	return "", head, nil
}

// ResolveFullRef reads the object of HEAD or of a full reference name. A reference
// that is known to be absent gives ("", false, nil). Git is asked only where the
// files cannot tell.
func ResolveFullRef(ctx context.Context, projectDir, ref string) (string, bool, error) {
	repo, err := discoverRepo(projectDir)
	if err != nil {
		return "", false, err
	}
	var oid string
	if ref == "HEAD" {
		_, oid, err = headFromFiles(repo)
	} else {
		oid, err = resolveRef(repo, ref)
	}
	if errors.Is(err, errPackedRefsDamaged) {
		return "", false, err
	}
	if err != nil && !errors.Is(err, ErrRefNotFound) {
		oid, err = resolveOptionalObjectWithGit(ctx, projectDir, ref)
		return oid, oid != "", err
	}
	return oid, oid != "", nil
}

// ReadBranch returns the current branch name from HEAD, or "" when detached.
func ReadBranch(projectDir string) (string, error) {
	repo, err := discoverRepo(projectDir)
	if err != nil {
		return "", err
	}
	head, err := readHead(repo)
	if err != nil {
		return "", err
	}
	// A detached HEAD, or a symref outside refs/heads, has no branch name.
	if ref, ok := headSymref(head); ok && strings.HasPrefix(ref, branchRefPrefix) {
		return strings.TrimPrefix(ref, branchRefPrefix), nil
	}
	return "", nil
}

// branchRefPrefix is where a checked-out branch lives.
const branchRefPrefix = "refs/heads/"

// readHead reads HEAD, which is per-worktree state: the shared HEAD names whatever
// the main worktree has checked out.
func readHead(repo gitrepo.Repo) (string, error) {
	head, found, err := readLooseRef(repo.GitDir, "HEAD")
	if err == nil && !found {
		err = errors.New("the repository has no HEAD")
	}
	return head, err
}

// headSymref reports the ref that HEAD or a loose reference points at, and false
// when it holds an object name.
func headSymref(head string) (string, bool) {
	ref, ok := strings.CutPrefix(head, "ref:")
	return strings.Trim(ref, gitSpace), ok
}

// gitSpace is what Git takes for white space. Names and paths can hold and end
// in any other space.
const gitSpace = " \t\r\n"

func trimGitSpace(raw []byte) string {
	return strings.Trim(string(raw), gitSpace)
}

// AheadBehind is the divergence of the current branch from its upstream tip.
type AheadBehind struct {
	Ahead  int
	Behind int
	// Upstream is remotes/<remote>/<branch> path when configured; empty if none.
	Upstream string
	// Exact marks counts resolved without a commit walk.
	Exact bool
}

// ReadAheadBehind resolves equal tips directly and leaves divergent counts inexact.
func ReadAheadBehind(projectDir string) (AheadBehind, error) {
	repo, err := discoverRepo(projectDir)
	if err != nil {
		return AheadBehind{}, err
	}
	branch, err := ReadBranch(projectDir)
	if err != nil {
		return AheadBehind{}, err
	}
	if branch == "" {
		return AheadBehind{Exact: true}, nil
	}
	upstream, err := readBranchUpstream(repo, branch)
	if err != nil {
		// Configuration errors defer counting to Git.
		return AheadBehind{}, err
	}
	if !upstream.configured {
		// A branch without an upstream has no divergence.
		return AheadBehind{Exact: true}, nil
	}
	localSHA, err := resolveRef(repo, branchRefPrefix+branch)
	if err != nil {
		return AheadBehind{}, err
	}
	// The merge ref names a branch; its fetched tip is a remote-tracking ref.
	short := strings.TrimPrefix(upstream.merge, branchRefPrefix)
	upstreamRef := "refs/remotes/" + upstream.remote + "/" + short
	upSHA, err := resolveRef(repo, upstreamRef)
	if err != nil {
		if errors.Is(err, ErrRefNotFound) {
			// An unfetched upstream has no tip to compare.
			return AheadBehind{Upstream: upstreamRef, Exact: true}, nil
		}
		return AheadBehind{}, err
	}
	out := AheadBehind{Upstream: upstreamRef}
	if localSHA == upSHA {
		out.Exact = true
		return out, nil
	}
	// Divergent tips require a commit walk.
	return out, nil
}

// gitLine is the one line of Git's output that is a name or a path.
func gitLine(raw []byte) string {
	return strings.TrimSuffix(string(raw), "\n")
}

// discoverRepo searches ancestors and separates worktree state from shared state.
func discoverRepo(projectDir string) (gitrepo.Repo, error) {
	repo, ok := gitrepo.Discover(projectDir)
	if !ok {
		return gitrepo.Repo{}, fmt.Errorf("%w: %s", ErrNotRepository, projectDir)
	}
	if repo.GitDir == "" || repo.CommonDir == "" {
		return gitrepo.Repo{}, fmt.Errorf("unresolved git directory layout for repository %s", repo.Root)
	}
	return repo, nil
}

// perWorktreeRefPrefixes names refs stored outside the common directory.
var perWorktreeRefPrefixes = []string{"refs/bisect/", "refs/worktree/", "refs/rewritten/"}

func isPerWorktreeRef(ref string) bool {
	for _, prefix := range perWorktreeRefPrefixes {
		if strings.HasPrefix(ref, prefix) {
			return true
		}
	}
	return false
}

const (
	maxSymrefDepth         = 16
	maxLooseRefBytes       = 4 << 10
	maxPackedRefsLineBytes = 64 << 10
)

// maxPackedRefsBytes caps total bytes streamed from packed-refs.
var maxPackedRefsBytes int64 = 16 << 20

// resolveRef reads the object of a full reference name, following symrefs. It
// returns ErrRefNotFound for a reference that is known to be absent; any other
// error means that the files cannot tell.
func resolveRef(repo gitrepo.Repo, ref string) (string, error) {
	if !FullReference(ref) {
		return "", fmt.Errorf("%w: %s", ErrRefNotFound, ref)
	}
	for range maxSymrefDepth + 1 {
		value, err := looseThenPacked(repo, ref, resolvePackedRef)
		if err != nil {
			return "", err
		}
		target, symbolic := headSymref(value)
		if !symbolic {
			return value, nil
		}
		if !FullReference(target) {
			return "", fmt.Errorf("ref %q names no reference", ref)
		}
		ref = target
	}
	return "", fmt.Errorf("symref depth limit exceeded resolving %q", ref)
}

// resolveRefIn resolves a ref inside an already-opened .git root without
// reopening by path or following metadata outside that directory.
func resolveRefIn(root *os.Root, ref string, depth int) (string, error) {
	if depth > maxSymrefDepth {
		return "", fmt.Errorf("symref depth limit exceeded resolving %q", ref)
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("empty ref")
	}
	rel, err := validRefRel(ref)
	if err != nil {
		return "", err
	}
	val, found, err := readLooseRefIn(root, rel, ref)
	if err != nil {
		return "", err
	}
	if found {
		if target, ok := headSymref(val); ok {
			return resolveRefIn(root, target, depth+1)
		}
		if isObjectName(val) {
			return val, nil
		}
		return "", fmt.Errorf("invalid loose ref %q", ref)
	}
	if isPerWorktreeRef(ref) {
		return "", fmt.Errorf("%w: %s", ErrRefNotFound, ref)
	}
	return resolvePackedRefIn(root, "", ref)
}

func validRefRel(ref string) (string, error) {
	cleanRel := filepath.Clean(filepath.FromSlash(ref))
	if cleanRel == "." || cleanRel == "" || filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid ref path %q", ref)
	}
	return cleanRel, nil
}

// FullReference reports whether Git allows a reference of this full name.
func FullReference(ref string) bool {
	return strings.HasPrefix(ref, "refs/") && branchNameShape(ref)
}

// looseThenPacked reads the object name or symref target of a reference. It reads
// in the order in which Git moves references into packed-refs, so that one which is
// moved meanwhile is seen in one of both places.
func looseThenPacked(repo gitrepo.Repo, ref string, packed func(commonDir, ref string) (string, error)) (string, error) {
	home := repo.CommonDir
	if isPerWorktreeRef(ref) {
		home = repo.WorktreeStorageDir()
	}
	value, found, err := readLooseRef(home, ref)
	if err != nil || found {
		// A packed value would be older than this file.
		return value, err
	}
	value, err = packed(repo.CommonDir, ref)
	if errors.Is(err, ErrRefNotFound) && !keepsReferencesInFiles(repo) {
		return "", fmt.Errorf("the files do not tell whether %s exists", ref)
	}
	return value, err
}

// keepsReferencesInFiles reports whether the repository is known to keep its
// references in files. The setting that names another storage counts wherever and
// however it is written; Git then answers.
func keepsReferencesInFiles(repo gitrepo.Repo) bool {
	config, err := os.ReadFile(filepath.Join(repo.CommonDir, "config"))
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	return err == nil && !bytes.Contains(bytes.ToLower(config), []byte("refstorage"))
}

// readLooseRef refuses links, also on the way to the file, so that nothing outside
// the repository is read. A link in place of the file whose text is the full name of a
// reference is a symref: Git writes HEAD so with core.preferSymlinkRefs.
func readLooseRef(home, ref string) (value string, found bool, err error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = root.Close() }()
	var info fs.FileInfo
	part := ""
	names := strings.Split(ref, "/")
	for i, name := range names {
		part = filepath.Join(part, name)
		info, err = root.Lstat(part)
		if noSuchFile(err) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if target, err := root.Readlink(part); err == nil && i == len(names)-1 && FullReference(target) {
				return "ref: " + target, true, nil
			}
			return "", false, refusedLink(home, part)
		}
	}
	if info.IsDir() {
		if ref == "HEAD" {
			return "", false, fmt.Errorf("ref %q is a directory", ref)
		}
		return "", false, nil
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("ref %q is not a regular file", ref)
	}
	// Git replaces the file to move the reference, and removes it once it is packed.
	f, err := gitrepo.OpenFileIn(root, part)
	if noSuchFile(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxLooseRefBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(raw) > maxLooseRefBytes {
		return "", false, fmt.Errorf("loose ref %q exceeds %d bytes", ref, maxLooseRefBytes)
	}
	value = trimGitSpace(raw)
	if _, symbolic := headSymref(value); !symbolic && !validObjectID(value) {
		return "", false, fmt.Errorf("loose ref %q is damaged", ref)
	}
	return value, true, nil
}

func readLooseRefIn(root *os.Root, rel, ref string) (string, bool, error) {
	linfo, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if linfo.Mode()&fs.ModeSymlink != 0 {
		return "", false, fmt.Errorf("ref %q is a symlink", ref)
	}
	if linfo.IsDir() {
		if rel == "HEAD" {
			return "", false, fmt.Errorf("ref %q is a directory", ref)
		}
		return "", false, nil
	}
	if !linfo.Mode().IsRegular() {
		return "", false, fmt.Errorf("ref %q is not a regular file", ref)
	}
	f, err := gitrepo.OpenFileIn(root, rel)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if !os.SameFile(linfo, info) {
		return "", false, fmt.Errorf("ref %q changed during read", ref)
	}
	if info.Size() > maxLooseRefBytes {
		return "", false, fmt.Errorf("loose ref %q exceeds %d bytes", ref, maxLooseRefBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxLooseRefBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(raw) > maxLooseRefBytes {
		return "", false, fmt.Errorf("loose ref %q exceeds %d bytes", ref, maxLooseRefBytes)
	}
	value := trimGitSpace(raw)
	if _, symbolic := headSymref(value); !symbolic && !validObjectID(value) {
		return "", false, fmt.Errorf("loose ref %q is damaged", ref)
	}
	return value, true, nil
}

// linkError refuses a link in the storage of a repository that is not followed.
type linkError struct {
	path string
	// missing is true when all storage parts link to a Git directory that is missing or unreadable.
	missing bool
	// others are the parts of the storage that do not link to the same place.
	others []string
}

func refusedLink(gitDir, path string) error {
	if gitrepo.LinkedStorageMissing(gitDir, path) {
		return &linkError{path: path, missing: true}
	}
	return &linkError{path: path, others: gitrepo.PartsNotLinkedWith(gitDir, path)}
}

func (e *linkError) Error() string {
	if e.missing {
		return "the repository's " + e.path + " links to a Git directory that is missing or unreadable"
	}
	return "the repository's " + e.path + " is a link that is not followed"
}

func (e *linkError) Unwrap() []error {
	paths := []string{".git/" + filepath.ToSlash(e.path)}
	if e.missing {
		return []error{ErrUnsafeGitStorage, operationRefusal("linked_storage_missing", paths...)}
	}
	for _, name := range e.others {
		paths = append(paths, ".git/"+name)
	}
	return []error{ErrUnsafeGitStorage, operationRefusal("storage_link_not_followed", paths...)}
}

// noSuchFile also covers a path below a file: beside the branch docs there can be
// no loose docs/new.
func noSuchFile(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// scanPackedRefs streams packed-refs under commonDir through an os.Root handle,
// rejecting symlinks, damaged lines, and files exceeding maxPackedRefsBytes.
func scanPackedRefs(commonDir string, visit func(oid, ref string, extra bool) (bool, error)) (bool, error) {
	root, err := os.OpenRoot(commonDir)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	return scanPackedRefsIn(root, commonDir, visit)
}

func parsePackedRefLine(line string) (oid, ref string, extra, isEntry bool, err error) {
	if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
		return "", "", false, false, nil
	}
	if line == "" {
		return "", "", false, false, fmt.Errorf("invalid packed-refs line: empty")
	}
	sep := strings.IndexAny(line, " \t")
	if sep < 0 {
		return "", "", false, false, fmt.Errorf("invalid packed-refs line: %q", line)
	}
	oid = line[:sep]
	rest := line[sep+1:]
	if !isObjectName(oid) || rest == "" {
		return "", "", false, false, fmt.Errorf("invalid packed-refs line: %q", line)
	}
	if ws := strings.IndexAny(rest, " \t"); ws >= 0 {
		if ws == 0 {
			return "", "", false, false, fmt.Errorf("invalid packed-refs line: %q", line)
		}
		return oid, rest[:ws], true, true, nil
	}
	return oid, rest, false, true, nil
}

func scanPackedRefsIn(root *os.Root, commonDir string, visit func(oid, ref string, extra bool) (bool, error)) (bool, error) {
	linfo, err := root.Lstat("packed-refs")
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if linfo.Mode()&fs.ModeSymlink != 0 {
		if commonDir != "" {
			return false, refusedLink(commonDir, "packed-refs")
		}
		return false, fmt.Errorf("packed-refs is a symlink")
	}
	if !linfo.Mode().IsRegular() {
		return false, fmt.Errorf("packed-refs is not a regular file")
	}
	// Git replaces the file as a whole; the one opened is complete.
	f, err := gitrepo.OpenFileIn(root, "packed-refs")
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !os.SameFile(linfo, info) {
		return false, fmt.Errorf("packed-refs changed during read")
	}
	limit := maxPackedRefsBytes
	if limit > 0 && info.Size() > limit {
		return false, fmt.Errorf("packed-refs exceeds %d bytes", limit)
	}
	var reader io.Reader = f
	var limited *io.LimitedReader
	if limit > 0 {
		limited = &io.LimitedReader{R: f, N: limit + 1}
		reader = limited
	}
	sc := bufio.NewScanner(reader)
	sc.Buffer(make([]byte, 4096), maxPackedRefsLineBytes)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := bufio.ScanLines(data, atEOF)
		if atEOF && len(data) > 0 && !bytes.Contains(data, []byte("\n")) {
			err = errPackedRefsDamaged
		}
		return advance, token, err
	})
	for sc.Scan() {
		if limited != nil && limited.N == 0 {
			return true, fmt.Errorf("packed-refs exceeds %d bytes", limit)
		}
		oid, ref, extra, ok, err := parsePackedRefLine(sc.Text())
		if err != nil {
			return true, err
		}
		if !ok {
			continue
		}
		stop, err := visit(oid, ref, extra)
		if err != nil {
			return true, err
		}
		if stop {
			return true, nil
		}
	}
	if err := sc.Err(); err != nil {
		return true, err
	}
	if limited != nil && limited.N == 0 {
		return true, fmt.Errorf("packed-refs exceeds %d bytes", limit)
	}
	return true, nil
}

// packedRefsHave reports a packed ref whose name has the prefix.
func packedRefsHave(commonDir, prefix string) (bool, error) {
	found := false
	_, err := scanPackedRefs(commonDir, func(_, ref string, extra bool) (bool, error) {
		if strings.HasPrefix(ref, prefix) {
			if extra {
				return false, fmt.Errorf("invalid packed-refs line for %q", ref)
			}
			found = true
			return true, nil
		}
		return false, nil
	})
	return found, err
}

// A damaged line can be the one that named the reference sought.
var errPackedRefsDamaged = errors.New("packed-refs is damaged")

// resolvePackedRef reads the shared packed-refs file, which only the common directory has.
func resolvePackedRef(commonDir, ref string) (string, error) {
	root, err := os.OpenRoot(commonDir)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", ref, err)
	}
	defer func() { _ = root.Close() }()
	return resolvePackedRefIn(root, commonDir, ref)
}

func resolvePackedRefIn(root *os.Root, commonDir, ref string) (string, error) {
	var found string
	exists, err := scanPackedRefsIn(root, commonDir, func(oid, name string, extra bool) (bool, error) {
		if name == ref {
			if extra {
				return false, fmt.Errorf("%w: invalid packed-refs line for %q", errPackedRefsDamaged, ref)
			}
			found = oid
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", ref, err)
	}
	if !exists || found == "" {
		return "", fmt.Errorf("%w: %s", ErrRefNotFound, ref)
	}
	return found, nil
}

// branchUpstream is the upstream one branch names in config.
type branchUpstream struct {
	remote string
	merge  string
	// configured is true only when the branch names both halves. Kept distinct from a read
	// failure, which is an error: "no upstream" is an answer, "cannot tell" is not.
	configured bool
}

// readBranchUpstream reads remote and merge keys from shared config.
// Worktree overrides require full config resolution.
func readBranchUpstream(repo gitrepo.Repo, branch string) (branchUpstream, error) {
	if _, err := os.Stat(filepath.Join(repo.GitDir, "config.worktree")); err == nil {
		return branchUpstream{}, fmt.Errorf("per-worktree config may override branch settings")
	}
	raw, err := gitrepo.File(filepath.Join(repo.CommonDir, "config")).Read(gitrepo.MaxConfigBytes)
	if err != nil {
		return branchUpstream{}, err
	}
	var remote, merge string
	section := []byte("[branch \"" + branch + "\"]")
	idx := bytes.Index(raw, section)
	if idx < 0 {
		return branchUpstream{}, nil
	}
	rest := raw[idx+len(section):]
	if next := bytes.IndexByte(rest, '['); next >= 0 {
		rest = rest[:next]
	}
	sc := bufio.NewScanner(bytes.NewReader(rest))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "remote":
			remote = val
		case "merge":
			merge = val
		}
	}
	if err := sc.Err(); err != nil {
		return branchUpstream{}, err
	}
	return branchUpstream{remote: remote, merge: merge, configured: remote != "" && merge != ""}, nil
}

func isObjectName(s string) bool {
	if n := len(s); n != 40 && n != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
