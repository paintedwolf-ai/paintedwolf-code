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
	return admin, verifyCommonPointer(admin, common)
}

func verifyCommonPointer(admin, common statedDir) error {
	commondirFile := filepath.Join(admin.path, "commondir")
	info, err := os.Lstat(commondirFile)
	if err != nil {
		return registrationFailure(err)
	}
	if !info.Mode().IsRegular() {
		return ErrNotRegistered
	}
	pointer, err := readSingleLine(commondirFile)
	if err != nil {
		return registrationFailure(err)
	}
	return verifySameDir(CommonDirFromPointer(admin.path, pointer), common)
}

// reversePointer returns the .git file that admin says it belongs to.
func reversePointer(admin statedDir) (string, error) {
	line, err := readSingleLine(filepath.Join(admin.path, "gitdir"))
	if err != nil {
		return "", registrationFailure(err)
	}
	dot := resolveAgainst(admin.path, line)
	if filepath.Base(dot) != dotGit {
		return "", ErrNotRegistered
	}
	return dot, nil
}

func verifyReversePointer(admin, candidate statedDir, dotLstat os.FileInfo) error {
	reverseDot, err := reversePointer(admin)
	if err != nil {
		return err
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
	out := inspectRegistration(commonDir, listedPath)
	if out.AdminDir != "" {
		// Git lists a checkout whose HEAD it cannot read, without its branch.
		if _, _, _, err := ReadCheckoutHead(out.CommonDir, out.AdminDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			out.Unread = true
		}
	}
	return out
}

func inspectRegistration(commonDir, listedPath string) RegisteredCheckout {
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
	admin, err := adminDirOf(commonCanon, rootCanon)
	if err == nil {
		out.AdminDir = admin
		out.AdminIdentity = entryIdentity(admin)
	}
	out.Unread = out.Unread || errors.Is(err, ErrRegistrationUnread)
	return out
}

// RecordedCheckoutRoot returns the folder that a recorded registration names
// now. adminDir is empty for a record that does not know it; recordedRoot then
// has to be the folder. ErrNotRegistered proves that the registration is gone.
func RecordedCheckoutRoot(commonDir, adminDir, recordedRoot string) (string, error) {
	if strings.TrimSpace(adminDir) == "" {
		root := canonicalOrClean(recordedRoot)
		_, err := adminDirOf(CanonicalDir(commonDir), root)
		return root, err
	}
	common, err := statDir(CanonicalDir(commonDir))
	if err != nil {
		return "", err
	}
	admin, err := statDir(CanonicalDir(adminDir))
	if err != nil {
		return "", err
	}
	if os.SameFile(admin.info, common.info) {
		if _, _, err := coreConfigValue(filepath.Join(common.path, "config"), "bare"); err != nil {
			return "", registrationFailure(err)
		}
		if primary := primaryWorktreeForCommonDir(common.path); primary != "" {
			return canonicalOrClean(primary), nil
		}
		return "", ErrNotRegistered
	}
	return registeredRoot(admin, common)
}

// registeredRoot is the folder a linked checkout's registration names, whether
// or not that folder exists.
func registeredRoot(admin, common statedDir) (string, error) {
	if err := verifyCommonPointer(admin, common); err != nil {
		return "", err
	}
	dot, err := reversePointer(admin)
	if err != nil {
		return "", err
	}
	return canonicalOrClean(filepath.Dir(dot)), nil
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

// adminDirOf finds the one registration that names root. ErrNotRegistered needs
// every registration to be readable, because an unreadable one may be root's.
func adminDirOf(commonCanon, root string) (string, error) {
	common, err := statDir(commonCanon)
	if err != nil {
		return "", err
	}
	worktrees := filepath.Join(commonCanon, "worktrees")
	entries, err := os.ReadDir(worktrees)
	if err != nil {
		return "", registrationFailure(err)
	}
	var matched string
	var unread error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		admin, err := statDir(CanonicalDir(filepath.Join(worktrees, entry.Name())))
		var named string
		if err == nil {
			named, err = registeredRoot(admin, common)
		}
		if errors.Is(err, ErrRegistrationUnread) {
			unread = err
		}
		if err != nil || named != root {
			continue
		}
		if matched != "" && matched != admin.path {
			return "", ErrNotRegistered
		}
		matched = admin.path
	}
	switch {
	case matched != "":
		return matched, nil
	case unread != nil:
		return "", unread
	}
	return "", ErrNotRegistered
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
// A failure is ErrNotRegistered or ErrRegistrationUnread.
func ContainingRegisteredCheckout(path string) (RegisteredCheckout, error) {
	dir := existingAncestorDir(path)
	if dir == "" {
		return RegisteredCheckout{}, ErrNotRegistered
	}
	root, err := findRoot(dir)
	if errors.Is(err, ErrNotRepository) {
		return RegisteredCheckout{}, ErrNotRegistered
	}
	if err != nil {
		return RegisteredCheckout{}, registrationFailure(err)
	}
	common := CanonicalDir(repoAt(root).CommonDir)
	if common == "" {
		return RegisteredCheckout{}, fmt.Errorf("%w: the repository at %s does not resolve", ErrRegistrationUnread, root)
	}
	if isMarkedBare(common) {
		return RegisteredCheckout{}, ErrNotRegistered
	}
	return VerifyRegisteredCheckout(common, root)
}

// ReadCheckoutHead reads the branch or the detached commit from adminDir/HEAD.
// Its error means that HEAD names neither.
func ReadCheckoutHead(commonDir, adminDir string) (branch, headSHA string, detached bool, err error) {
	line, err := readSingleLine(filepath.Join(adminDir, "HEAD"))
	if err != nil {
		return "", "", false, fmt.Errorf("%w: %w", ErrRegistrationUnread, err)
	}
	if ref, ok := strings.CutPrefix(line, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		branch = strings.TrimPrefix(ref, "refs/heads/")
		if commonDir != "" && ref != "" {
			if sha, refExists, refValid := readOptionalSingleLine(filepath.Join(commonDir, filepath.FromSlash(ref))); refExists && refValid && isHexHash(sha) {
				headSHA = sha
			}
		}
		return branch, headSHA, false, nil
	}
	if isHexHash(line) {
		return "", line, true, nil
	}
	return "", "", false, fmt.Errorf("%w: HEAD names no branch or commit", ErrRegistrationUnread)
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
