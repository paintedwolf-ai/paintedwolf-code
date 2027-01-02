package confine

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fspath"
)

// KeyMaterial is the key-material pack's floor: the protected key paths and
// the OS credential stores among them.
type KeyMaterial struct {
	Paths    []string
	OSStores OSCredentialStores
}

// keyMaterialSource supplies the catalogued key-material floor, installed
// fail-closed at boot from the shipped pack. It and the CLI credential-file
// stores are read together at every refusal, so both are pack data.
var keyMaterialSource atomic.Pointer[func() KeyMaterial]

// SetKeyMaterialSource installs the pack-derived key-material floor and
// returns the one it replaced.
func SetKeyMaterialSource(fn func() KeyMaterial) (previous func() KeyMaterial) {
	var next *func() KeyMaterial
	if fn != nil {
		next = &fn
	}
	if old := keyMaterialSource.Swap(next); old != nil {
		return *old
	}
	return nil
}

// installedKeyMaterial returns the raw catalogue, or none when no source is
// installed.
func installedKeyMaterial() KeyMaterial {
	fn := keyMaterialSource.Load()
	if fn == nil {
		return KeyMaterial{}
	}
	return (*fn)()
}

// keyMaterialTreeRoots resolves the floor under the user's home directory.
func keyMaterialTreeRoots() []string {
	return expandHomePaths(installedKeyMaterial().Paths)
}

var keyMaterialPathsMemo sourceFloorMemo[func() KeyMaterial]

// keyMaterialPathsResolved canonicalizes the key-material floor once per
// source and home directory.
func keyMaterialPathsResolved() []string {
	return keyMaterialPathsMemo.get(keyMaterialSource.Load(), func() []string {
		return resolveEach(keyMaterialTreeRoots())
	})
}

// KeyMaterialWritePaths returns resolved protected key paths.
func KeyMaterialWritePaths() []string { return keyMaterialPathsResolved() }

// KeyMaterialReadDenyPaths is the command-plane read floor: the same key trees,
// denied for reads until a declared read_path or credential_store grant opens
// an exception. CLI credential files outside this floor stay readable.
func KeyMaterialReadDenyPaths() []string { return keyMaterialPathsResolved() }

// OSCredentialStores are the key-material paths the operating system's
// credential stores occupy; Readable are the store directories a credential
// store grant opens for reading as a whole. The installed key-material source
// declares them.
type OSCredentialStores struct {
	Paths    []string
	Readable []string
}

func (s OSCredentialStores) denies(p string) bool {
	for _, storePath := range resolveEach(expandHomePaths(s.Paths)) {
		if fspath.PathEqual(p, storePath) {
			return true
		}
	}
	return false
}

// credentialStorePathsSource supplies catalogued CLI credential-file paths for
// the write floor (distinct from Request.CredentialStore, which governs read
// access to the host OS credential store).
var credentialStorePathsSource atomic.Pointer[func() []string]

// SetCredentialStorePathsSource installs the pack-derived CLI credential-file
// write floor paths and returns the ones it replaced.
func SetCredentialStorePathsSource(fn func() []string) (previous func() []string) {
	var next *func() []string
	if fn != nil {
		next = &fn
	}
	if old := credentialStorePathsSource.Swap(next); old != nil {
		return *old
	}
	return nil
}

var credentialStorePathsMemo sourceFloorMemo[func() []string]

// CredentialStorePaths returns resolved catalogued CLI credential-file write floor paths.
func CredentialStorePaths() []string {
	fn := credentialStorePathsSource.Load()
	if fn == nil {
		return nil
	}
	return credentialStorePathsMemo.get(fn, func() []string {
		return resolveEach(expandHomePaths((*fn)()))
	})
}

func expandHomePaths(paths []string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		switch {
		case p == "":
			continue
		case strings.HasPrefix(p, "~/"):
			if home == "" {
				continue
			}
			out = append(out, filepath.Join(home, p[2:]))
		case filepath.IsAbs(p):
			out = append(out, filepath.Clean(p))
		}
	}
	return out
}

var darwinLoginKeychainFiles = []string{
	"login.keychain-db",
	"login.keychain",
}

// declaresDarwinKeychains reports whether stores explicitly declares
// ~/Library/Keychains and that directory is neither a symlink escape nor under
// the control plane.
func (s OSCredentialStores) declaresDarwinKeychains() (lexicalDir, canonicalDir string, ok bool) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", "", false
	}
	lexicalDir = filepath.Clean(filepath.Join(home, "Library", "Keychains"))
	declared := false
	for _, storePath := range expandHomePaths(s.Paths) {
		if fspath.PathEqual(lexicalDir, storePath) {
			declared = true
			break
		}
	}
	if !declared {
		return "", "", false
	}
	parent := fspath.CanonicalPath(filepath.Dir(lexicalDir))
	if parent == "" {
		parent = filepath.Dir(lexicalDir)
	}
	expectedCanonical := filepath.Join(parent, filepath.Base(lexicalDir))
	canonicalDir = fspath.CanonicalPath(lexicalDir)
	if canonicalDir == "" {
		canonicalDir = expectedCanonical
	}
	if !fspath.PathEqual(canonicalDir, expectedCanonical) {
		return "", "", false
	}
	for _, root := range controlPlaneReadDenyRootsResolved() {
		if fspath.PathAtOrUnder(lexicalDir, root) || fspath.PathAtOrUnder(canonicalDir, root) {
			return "", "", false
		}
	}
	return lexicalDir, canonicalDir, true
}

// darwinLoginKeychainLiterals returns the exact login keychain database paths
// admitted read-only when CredentialStore is granted and Keychains is declared.
func darwinLoginKeychainLiterals(stores OSCredentialStores) []string {
	lexicalDir, canonicalDir, ok := stores.declaresDarwinKeychains()
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, name := range darwinLoginKeychainFiles {
		add(filepath.Join(canonicalDir, name))
		if resolved := fspath.CanonicalPath(filepath.Join(canonicalDir, name)); resolved != "" && fspath.PathAtOrUnder(resolved, canonicalDir) {
			add(resolved)
		}
		if lexicalDir != canonicalDir {
			add(filepath.Join(lexicalDir, name))
		}
	}
	sort.Strings(out)
	return out
}

// darwinLoginKeychainMetadataDirs returns the Keychains directory paths that
// require file-read-metadata traversal when CredentialStore is granted and
// Keychains is declared.
func darwinLoginKeychainMetadataDirs(stores OSCredentialStores) []string {
	lexicalDir, canonicalDir, ok := stores.declaresDarwinKeychains()
	if !ok {
		return nil
	}
	if canonicalDir == lexicalDir {
		return []string{lexicalDir}
	}
	out := []string{canonicalDir, lexicalDir}
	sort.Strings(out)
	return out
}

// credentialStoreReadRoots returns the declared readable OS credential store
// directories admitted read-only when CredentialStore is granted.
func credentialStoreReadRoots(stores OSCredentialStores) []string {
	controlRoots := controlPlaneReadDenyRootsResolved()
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		for _, root := range controlRoots {
			if fspath.PathAtOrUnder(p, root) {
				return
			}
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, lexical := range expandHomePaths(stores.Readable) {
		parent := fspath.CanonicalPath(filepath.Dir(lexical))
		if parent == "" {
			parent = filepath.Dir(lexical)
		}
		expectedCanonical := filepath.Join(parent, filepath.Base(lexical))
		resolved := fspath.CanonicalPath(lexical)
		if resolved == "" {
			resolved = expectedCanonical
		}
		// Reject symlinks that redirect the store outside its expected location.
		if !fspath.PathAtOrUnder(resolved, expectedCanonical) {
			continue
		}
		add(resolved)
		if lexical != resolved {
			add(lexical)
		}
	}
	sort.Strings(out)
	return out
}

func mergeSortedStrings(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	sort.Strings(out)
	return out
}

// sourceFloorMemo holds a pack-source floor resolved for one installed source
// and home directory; a new source or home re-resolves. Config-dir floors are
// never memoized: the config dir may be retargeted at runtime.
type sourceFloorMemo[S any] struct {
	current atomic.Pointer[sourceResolvedFloor[S]]
}

type sourceResolvedFloor[S any] struct {
	src   *S
	home  string
	paths []string
}

func (m *sourceFloorMemo[S]) get(src *S, resolve func() []string) []string {
	home := homeDir()
	if c := m.current.Load(); c != nil && c.src == src && c.home == home {
		return c.paths
	}
	paths := resolve()
	m.current.Store(&sourceResolvedFloor[S]{src: src, home: home, paths: paths})
	return paths
}

func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}
