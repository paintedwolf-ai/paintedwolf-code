package gitrepo

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
)

// CheckoutKind distinguishes the repository's primary working tree from linked worktrees.
type CheckoutKind string

const (
	CheckoutPrimary CheckoutKind = "primary"
	CheckoutLinked  CheckoutKind = "linked"
)

// RegisteredCheckout records a verified checkout registration and its filesystem identities.
type RegisteredCheckout struct {
	Kind             CheckoutKind
	Root             string
	AdminDir         string
	CommonDir        string
	Available        bool
	CommonIdentity   string
	AdminIdentity    string
	WorktreeIdentity string
	// Unread means the registration could not be read; Available then says nothing.
	Unread bool
}

// CommonRepository resolves the canonical shared Git directory for a working tree or bare repository.
func CommonRepository(dir string) (commonDir, primaryRoot string, bare, ok bool) {
	if strings.TrimSpace(dir) == "" {
		return "", "", false, false
	}
	canon := CanonicalDir(dir)
	if canon == "" {
		return "", "", false, false
	}
	if repo, found := Discover(canon); found && repo.CommonDir != "" {
		commonCanon := CanonicalDir(repo.CommonDir)
		if commonCanon == "" {
			return "", "", false, false
		}
		if info, err := os.Stat(commonCanon); err != nil || !info.IsDir() {
			return "", "", false, false
		}
		if isMarkedBare(commonCanon) {
			return commonCanon, "", true, true
		}
		primary := primaryWorktreeForCommonDir(commonCanon)
		return commonCanon, primary, false, true
	}
	if isBareRepository(canon) {
		return canon, "", true, true
	}
	return "", "", false, false
}

// ErrNotRegistered means that the folder is no checkout of the repository.
var ErrNotRegistered = errors.New("not a registered checkout of this repository")

// ErrRegistrationUnread means that Git's registration files could not be read,
// so nothing is known about the folder.
var ErrRegistrationUnread = errors.New("checkout registration could not be read")

func registrationFailure(err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, errMalformedLine) {
		return ErrNotRegistered
	}
	return fmt.Errorf("%w: %w", ErrRegistrationUnread, err)
}

// VerifyRegisteredCheckout verifies forward and reverse Git metadata between commonDir and candidateDir.
// A failure is ErrNotRegistered or ErrRegistrationUnread.
func VerifyRegisteredCheckout(commonDir, candidateDir string) (RegisteredCheckout, error) {
	common, err := statDir(CanonicalDir(commonDir))
	if err != nil {
		return RegisteredCheckout{}, err
	}
	candidate, err := statDir(CanonicalDir(candidateDir))
	if err != nil {
		return RegisteredCheckout{}, err
	}
	if os.SameFile(common.info, candidate.info) {
		return RegisteredCheckout{}, ErrNotRegistered
	}
	dot := WorktreeEntry(candidate.path)
	dotLstat, err := os.Lstat(dot)
	if err != nil {
		return RegisteredCheckout{}, registrationFailure(err)
	}
	if dotInfo, statErr := os.Stat(dot); statErr != nil {
		return RegisteredCheckout{}, registrationFailure(statErr)
	} else if dotInfo.IsDir() {
		if !os.SameFile(dotInfo, common.info) {
			return RegisteredCheckout{}, ErrNotRegistered
		}
		if err := verifyPrimaryCheckout(common, candidate); err != nil {
			return RegisteredCheckout{}, err
		}
		return registeredCheckout(CheckoutPrimary, common, common, candidate)
	}
	if !dotLstat.Mode().IsRegular() {
		return RegisteredCheckout{}, ErrNotRegistered
	}
	admin, err := linkedAdminDir(common, candidate, dot)
	if err != nil {
		return RegisteredCheckout{}, err
	}
	if err := verifyReversePointer(admin, candidate, dotLstat); err != nil {
		return RegisteredCheckout{}, err
	}
	return registeredCheckout(CheckoutLinked, common, admin, candidate)
}

type statedDir struct {
	path string
	info os.FileInfo
}

func statDir(path string) (statedDir, error) {
	if path == "" {
		return statedDir{}, ErrNotRegistered
	}
	info, err := os.Stat(path)
	if err != nil {
		return statedDir{}, registrationFailure(err)
	}
	if !info.IsDir() {
		return statedDir{}, ErrNotRegistered
	}
	return statedDir{path: path, info: info}, nil
}

func verifySameDir(path string, want statedDir) error {
	got, err := statDir(path)
	if err != nil {
		return err
	}
	if !os.SameFile(got.info, want.info) {
		return ErrNotRegistered
	}
	return nil
}

func verifyPrimaryCheckout(common, candidate statedDir) error {
	config := filepath.Join(common.path, "config")
	bare, _, err := coreConfigValue(config, "bare")
	if err != nil {
		return registrationFailure(err)
	}
	if isTrue(bare) {
		return ErrNotRegistered
	}
	if line, err := readSingleLine(filepath.Join(common.path, "commondir")); err == nil {
		if err := verifySameDir(CommonDirFromPointer(common.path, line), common); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return registrationFailure(err)
	}
	configured, _, err := coreConfigValue(config, "worktree")
	if err != nil {
		return registrationFailure(err)
	}
	if strings.TrimSpace(configured) != "" {
		return verifySameDir(resolveAgainst(common.path, configured), candidate)
	}
	return nil
}

// linkedAdminDir follows the checkout's pointer to its directory under the
// repository's worktrees.
func linkedAdminDir(common, candidate statedDir, dot string) (statedDir, error) {
	line, err := readSingleLine(dot)
	if err != nil {
		return statedDir{}, registrationFailure(err)
	}
	admin, err := statDir(CanonicalDir(GitDirFromPointer(candidate.path, line)))
	if err != nil {
		return statedDir{}, err
	}
	worktrees, err := statDir(filepath.Join(common.path, "worktrees"))
	if err != nil {
		return statedDir{}, err
	}
	if os.SameFile(admin.info, worktrees.info) {
		return statedDir{}, ErrNotRegistered
	}
	if err := verifySameDir(filepath.Dir(admin.path), worktrees); err != nil {
		return statedDir{}, err
	}
	commondirFile := filepath.Join(admin.path, "commondir")
	info, err := os.Lstat(commondirFile)
	if err != nil {
		return statedDir{}, registrationFailure(err)
	}
	if !info.Mode().IsRegular() {
		return statedDir{}, ErrNotRegistered
	}
	pointer, err := readSingleLine(commondirFile)
	if err != nil {
		return statedDir{}, registrationFailure(err)
	}
	return admin, verifySameDir(CommonDirFromPointer(admin.path, pointer), common)
}

func verifyReversePointer(admin, candidate statedDir, dotLstat os.FileInfo) error {
	line, err := readSingleLine(filepath.Join(admin.path, "gitdir"))
	if err != nil {
		return registrationFailure(err)
	}
	reverseDot := resolveAgainst(admin.path, line)
	if filepath.Base(reverseDot) != dotGit {
		return ErrNotRegistered
	}
	reverse, err := os.Lstat(reverseDot)
	if err != nil {
		return registrationFailure(err)
	}
	if !reverse.Mode().IsRegular() || !os.SameFile(dotLstat, reverse) {
		return ErrNotRegistered
	}
	return verifySameDir(filepath.Dir(reverseDot), candidate)
}

func registeredCheckout(kind CheckoutKind, common, admin, candidate statedDir) (RegisteredCheckout, error) {
	var identities [3]string
	for i, dir := range []statedDir{common, admin, candidate} {
		id, err := fspath.EntryIdentity(dir.path)
		if err != nil {
			return RegisteredCheckout{}, registrationFailure(err)
		}
		identities[i] = id
	}
	return RegisteredCheckout{
		Kind:             kind,
		Root:             candidate.path,
		AdminDir:         admin.path,
		CommonDir:        common.path,
		Available:        true,
		CommonIdentity:   identities[0],
		AdminIdentity:    identities[1],
		WorktreeIdentity: identities[2],
	}, nil
}

// InspectListedCheckout classifies an entry reported by `git worktree list --porcelain -z`.
// Unavailable entries still retain their administrative directory identity when uniquely matched.
func InspectListedCheckout(commonDir, listedPath string) RegisteredCheckout {
	verified, err := VerifyRegisteredCheckout(commonDir, listedPath)
	if err == nil {
		return verified
	}
	commonCanon := CanonicalDir(commonDir)
	rootCanon := canonicalOrClean(listedPath)
	out := RegisteredCheckout{
		Kind:           CheckoutLinked,
		Root:           rootCanon,
		CommonDir:      commonCanon,
		Available:      false,
		Unread:         errors.Is(err, ErrRegistrationUnread),
		CommonIdentity: entryIdentity(commonCanon),
	}
	if commonCanon == "" || rootCanon == "" {
		return out
	}
	if primary := primaryWorktreeForCommonDir(commonCanon); primary != "" && canonicalOrClean(primary) == rootCanon {
		out.Kind = CheckoutPrimary
		out.AdminDir = commonCanon
		out.AdminIdentity = out.CommonIdentity
		return out
	}
	if adminCanon, ok := matchAdminDirByReversePointer(commonCanon, listedPath); ok {
		out.AdminDir = adminCanon
		out.AdminIdentity = entryIdentity(adminCanon)
	}
	return out
}

// ProjectSubtree maps attachedRootPath from sourceToplevel onto targetCheckoutRoot,
// refusing nested repository boundaries inside the projected path.
func ProjectSubtree(sourceToplevel, targetCheckoutRoot, attachedRootPath string) (string, bool) {
	srcTop := canonicalOrClean(sourceToplevel)
	rootCanon := canonicalOrClean(attachedRootPath)
	if srcTop == "" || rootCanon == "" || strings.TrimSpace(targetCheckoutRoot) == "" {
		return "", false
	}
	dstClean, err := filepath.Abs(targetCheckoutRoot)
	if err != nil {
		return "", false
	}
	dstClean = filepath.Clean(dstClean)
	rel, err := filepath.Rel(srcTop, rootCanon)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return dstClean, true
	}
	cur := dstClean
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if IsRoot(cur) {
			return "", false
		}
	}
	return cur, true
}

func matchAdminDirByReversePointer(commonCanon, listedPath string) (string, bool) {
	commonInfo, err := os.Stat(commonCanon)
	if err != nil || !commonInfo.IsDir() {
		return "", false
	}
	entries, err := os.ReadDir(filepath.Join(commonCanon, "worktrees"))
	if err != nil {
		return "", false
	}
	wantRoot := canonicalOrClean(listedPath)
	var matched string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		adminDir := CanonicalDir(filepath.Join(commonCanon, "worktrees", entry.Name()))
		if adminDir == "" {
			continue
		}
		commondirFile := filepath.Join(adminDir, "commondir")
		if info, lstatErr := os.Lstat(commondirFile); lstatErr != nil || !info.Mode().IsRegular() {
			continue
		}
		resolvedCommon := readCommonDir(adminDir)
		resolvedInfo, statErr := os.Stat(resolvedCommon)
		if statErr != nil || !os.SameFile(resolvedInfo, commonInfo) {
			continue
		}
		line, exists, valid := readOptionalSingleLine(filepath.Join(adminDir, "gitdir"))
		if !exists || !valid {
			continue
		}
		reverseDot := resolveAgainst(adminDir, line)
		if filepath.Base(reverseDot) != dotGit {
			continue
		}
		if canonicalOrClean(filepath.Dir(reverseDot)) != wantRoot {
			continue
		}
		if matched != "" && matched != adminDir {
			return "", false
		}
		matched = adminDir
	}
	return matched, matched != ""
}

func primaryWorktreeForCommonDir(commonCanon string) string {
	if isMarkedBare(commonCanon) {
		return ""
	}
	if configured := configuredWorktree(commonCanon); configured != "" {
		return CanonicalDir(configured)
	}
	if filepath.Base(commonCanon) == dotGit {
		return CanonicalDir(filepath.Dir(commonCanon))
	}
	return ""
}

func isMarkedBare(commonCanon string) bool {
	val, ok := readCoreConfigValue(filepath.Join(commonCanon, "config"), "bare")
	return ok && isTrue(val)
}

func isTrue(value string) bool { return strings.EqualFold(strings.TrimSpace(value), "true") }

func configuredWorktree(commonCanon string) string {
	val, ok := readCoreConfigValue(filepath.Join(commonCanon, "config"), "worktree")
	if !ok || strings.TrimSpace(val) == "" {
		return ""
	}
	return resolveAgainst(commonCanon, val)
}

func readCoreConfigValue(configPath, key string) (string, bool) {
	value, found, _ := coreConfigValue(configPath, key)
	return value, found
}

// coreConfigValue reads a missing file as one without the key.
func coreConfigValue(configPath, key string) (value string, found bool, err error) {
	// #nosec G304 -- configPath is fixed at <commonDir>/config.
	f, err := os.Open(configPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	inCore := false
	for scanner.Scan() {
		raw := scanner.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			inCore = strings.EqualFold(section, "core")
			continue
		}
		if !inCore {
			continue
		}
		k, v, hasEq := strings.Cut(trimmed, "=")
		if !strings.EqualFold(strings.TrimSpace(k), key) {
			continue
		}
		if !hasEq {
			value = "true"
			found = true
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		value = v
		found = true
	}
	return value, found, scanner.Err()
}

func entryIdentity(path string) string {
	if path == "" {
		return ""
	}
	id, err := fspath.EntryIdentity(path)
	if err != nil {
		return ""
	}
	return id
}

func canonicalOrClean(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	abs = filepath.Clean(abs)
	if canon := fspath.CanonicalPath(abs); canon != "" {
		return filepath.FromSlash(canon)
	}
	return abs
}

// ContainingRegisteredCheckout resolves the nearest enclosing Git working tree
// for path and verifies its forward and reverse registration metadata.
func ContainingRegisteredCheckout(path string) (RegisteredCheckout, bool) {
	dir := existingAncestorDir(path)
	if dir == "" {
		return RegisteredCheckout{}, false
	}
	repo, ok := Discover(dir)
	if !ok || repo.Root == "" || repo.CommonDir == "" {
		return RegisteredCheckout{}, false
	}
	commonCanon := CanonicalDir(repo.CommonDir)
	if commonCanon == "" || isMarkedBare(commonCanon) {
		return RegisteredCheckout{}, false
	}
	reg, err := VerifyRegisteredCheckout(commonCanon, repo.Root)
	return reg, err == nil
}

// ReadCheckoutHead reads branch and detached HEAD state directly from adminDir/HEAD.
func ReadCheckoutHead(commonDir, adminDir string) (branch, headSHA string, detached bool) {
	line, exists, valid := readOptionalSingleLine(filepath.Join(adminDir, "HEAD"))
	if !exists || !valid || line == "" {
		return "", "", false
	}
	if strings.HasPrefix(line, "ref:") {
		ref := strings.TrimSpace(strings.TrimPrefix(line, "ref:"))
		branch = strings.TrimPrefix(ref, "refs/heads/")
		if commonDir != "" && ref != "" {
			if sha, refExists, refValid := readOptionalSingleLine(filepath.Join(commonDir, filepath.FromSlash(ref))); refExists && refValid && isHexHash(sha) {
				headSHA = sha
			}
		}
		return branch, headSHA, false
	}
	if isHexHash(line) {
		return "", line, true
	}
	return "", "", false
}

func existingAncestorDir(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return ""
	}
	cur := filepath.Clean(abs)
	for {
		if info, statErr := os.Stat(cur); statErr == nil {
			if info.IsDir() {
				return CanonicalDir(cur)
			}
			parent := filepath.Dir(cur)
			if parent != "" {
				return CanonicalDir(parent)
			}
			return ""
		}
		next := filepath.Dir(cur)
		if next == cur || next == "" {
			return ""
		}
		cur = next
	}
}

func isHexHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}
