package git

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

// ReadHeadSHA resolves HEAD to a 40-char (or abbreviated) object name via
// direct.git format reads — no subprocess.
func ReadHeadSHA(projectDir string) (string, error) {
	repo, err := discoverRepo(projectDir)
	if err != nil {
		return "", err
	}
	head, err := readHead(repo)
	if err != nil {
		return "", err
	}
	if ref, ok := headSymref(head); ok {
		return resolveRef(repo, ref)
	}
	if isObjectName(head) {
		return head, nil
	}
	return "", fmt.Errorf("unrecognized HEAD: %q", head)
}

// ResolveFullRef resolves a full refs/... reference in projectDir across worktree-local,
// loose, symref, and packed-refs storage without spawning git. Missing refs return ("", false, nil).
func ResolveFullRef(projectDir, ref string) (string, bool, error) {
	repo, err := discoverRepo(projectDir)
	if err != nil {
		return "", false, err
	}
	oid, err := resolveRef(repo, ref)
	if err != nil {
		if errors.Is(err, ErrRefNotFound) || errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	return oid, true, nil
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

// readHead returns the trimmed contents of HEAD, which is per-worktree state: the shared
// HEAD names whatever the main worktree has checked out.
func readHead(repo gitrepo.Repo) (string, error) {
	raw, err := gitrepo.File(filepath.Join(repo.GitDir, "HEAD")).Read(gitrepo.MaxRefBytes)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// headSymref reports the ref HEAD points at, and false when HEAD is detached.
func headSymref(head string) (string, bool) {
	const prefix = "ref: "
	if !strings.HasPrefix(head, prefix) {
		return "", false
	}
	ref := strings.TrimSpace(strings.TrimPrefix(head, prefix))
	if ref == "" {
		return "", false
	}
	return ref, true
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
	// A local upstream (remote ".") tracks the local merge ref directly;
	// a named remote tracks its fetched remote-tracking ref.
	var upstreamRef string
	if upstream.remote == "." {
		upstreamRef = upstream.merge
		if !strings.HasPrefix(upstreamRef, "refs/") {
			upstreamRef = branchRefPrefix + upstreamRef
		}
	} else {
		short := strings.TrimPrefix(upstream.merge, branchRefPrefix)
		upstreamRef = "refs/remotes/" + upstream.remote + "/" + short
	}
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
	maxRefReadAttempts     = 5
)

// maxPackedRefsBytes caps total bytes streamed from packed-refs.
var maxPackedRefsBytes int64 = 16 << 20

// resolveRef reads a ref to an object name, following symrefs.
//
// Storage is decided per hop because a per-worktree HEAD may point at a shared branch.
func resolveRef(repo gitrepo.Repo, ref string) (string, error) {
	return resolveRefDepth(repo, ref, 0)
}

func resolveRefDepth(repo gitrepo.Repo, ref string, depth int) (string, error) {
	if depth > maxSymrefDepth {
		return "", fmt.Errorf("symref depth limit exceeded resolving %q", ref)
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("empty ref")
	}
	perWorktree := isPerWorktreeRef(ref)
	home := repo.CommonDir
	if perWorktree {
		home = repo.GitDir
	}
	if _, err := refPathUnder(home, filepath.FromSlash(ref)); err != nil {
		return "", err
	}
	rel := filepath.Clean(filepath.FromSlash(ref))
	val, found, err := readLooseRef(home, rel, ref)
	if err != nil {
		return "", err
	}
	if found {
		if target, ok := headSymref(val); ok {
			return resolveRefDepth(repo, target, depth+1)
		}
		if isObjectName(val) {
			return val, nil
		}
		return "", fmt.Errorf("invalid loose ref %q", ref)
	}
	if perWorktree {
		return "", fmt.Errorf("%w: %s", ErrRefNotFound, ref)
	}
	return resolvePackedRef(repo.CommonDir, ref)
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
	return resolvePackedRefIn(root, ref)
}

func validRefRel(ref string) (string, error) {
	cleanRel := filepath.Clean(filepath.FromSlash(ref))
	if cleanRel == "." || cleanRel == "" || filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid ref path %q", ref)
	}
	return cleanRel, nil
}

func readLooseRef(home, rel, ref string) (string, bool, error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = root.Close() }()
	return readLooseRefIn(root, rel, ref)
}

func readLooseRefIn(root *os.Root, rel, ref string) (string, bool, error) {
	for attempt := range maxRefReadAttempts {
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
			if errors.Is(err, fs.ErrNotExist) && attempt+1 < maxRefReadAttempts {
				continue
			}
			return "", false, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return "", false, err
		}
		if !os.SameFile(linfo, info) {
			_ = f.Close()
			if attempt+1 < maxRefReadAttempts {
				continue
			}
			return "", false, fmt.Errorf("ref %q changed during read", ref)
		}
		if info.Size() > maxLooseRefBytes {
			_ = f.Close()
			return "", false, fmt.Errorf("loose ref %q exceeds %d bytes", ref, maxLooseRefBytes)
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxLooseRefBytes+1))
		_ = f.Close()
		if err != nil {
			return "", false, err
		}
		if int64(len(raw)) > maxLooseRefBytes {
			return "", false, fmt.Errorf("loose ref %q exceeds %d bytes", ref, maxLooseRefBytes)
		}
		return strings.TrimSpace(string(raw)), true, nil
	}
	return "", false, fmt.Errorf("ref %q changed during read", ref)
}

// refPathUnder joins rel under dir and rejects path escape (.. / absolute).
func refPathUnder(dir, rel string) (string, error) {
	dir = filepath.Clean(dir)
	cleanRel := filepath.Clean(rel)
	if cleanRel == "." || cleanRel == "" || filepath.IsAbs(cleanRel) {
		return "", fmt.Errorf("invalid ref path %q", rel)
	}
	joined := filepath.Join(dir, cleanRel)
	if joined != dir && !strings.HasPrefix(joined, dir+string(os.PathSeparator)) {
		return "", fmt.Errorf("ref escapes git dir: %q", rel)
	}
	return joined, nil
}

// scanPackedRefs streams packed-refs under commonDir through an os.Root handle,
// rejecting symlinks, damaged lines, and files exceeding maxPackedRefsBytes.
func scanPackedRefs(commonDir string, visit func(oid, ref string, extra bool) (bool, error)) (bool, error) {
	root, err := os.OpenRoot(commonDir)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	return scanPackedRefsIn(root, visit)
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

func scanPackedRefsIn(root *os.Root, visit func(oid, ref string, extra bool) (bool, error)) (bool, error) {
	var f *os.File
	var info fs.FileInfo
	for attempt := range maxRefReadAttempts {
		linfo, err := root.Lstat("packed-refs")
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !linfo.Mode().IsRegular() {
			return false, fmt.Errorf("packed-refs is not a regular file")
		}
		opened, err := gitrepo.OpenFileIn(root, "packed-refs")
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && attempt+1 < maxRefReadAttempts {
				continue
			}
			return false, err
		}
		st, err := opened.Stat()
		if err != nil {
			_ = opened.Close()
			return false, err
		}
		if !os.SameFile(linfo, st) {
			_ = opened.Close()
			if attempt+1 < maxRefReadAttempts {
				continue
			}
			return false, fmt.Errorf("packed-refs changed during read")
		}
		f, info = opened, st
		break
	}
	if f == nil {
		return false, fmt.Errorf("packed-refs changed during read")
	}
	defer func() { _ = f.Close() }()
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

// resolvePackedRef reads the shared packed-refs file, which only the common directory has.
func resolvePackedRef(commonDir, ref string) (string, error) {
	root, err := os.OpenRoot(commonDir)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", ref, err)
	}
	defer func() { _ = root.Close() }()
	return resolvePackedRefIn(root, ref)
}

func resolvePackedRefIn(root *os.Root, ref string) (string, error) {
	var found string
	exists, err := scanPackedRefsIn(root, func(oid, name string, extra bool) (bool, error) {
		if name == ref {
			if extra {
				return false, fmt.Errorf("invalid packed-refs line for %q", ref)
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
