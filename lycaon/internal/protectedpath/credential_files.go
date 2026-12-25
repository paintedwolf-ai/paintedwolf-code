package protectedpath

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// CredentialGroup names one group of credential files that asks when read.
type CredentialGroup string

const (
	// PrivateKeys are key files and key stores.
	PrivateKeys CredentialGroup = "private_keys"
	// Credentials are files whose purpose is to hold credentials.
	Credentials CredentialGroup = "credentials"
)

// credentialFileCatalog is the bundled credential-file catalog.
type credentialFileCatalog struct {
	Version                int      `yaml:"version"`
	PrivateKeys            []string `yaml:"private_keys"`
	KeyStores              []string `yaml:"key_stores"`
	Credentials            []string `yaml:"credentials"`
	ToolSettings           []string `yaml:"tool_settings"`
	Examples               []string `yaml:"examples"`
	PublicKeys             []string `yaml:"public_keys"`
	SourceEndings          []string `yaml:"source_endings"`
	CertificateAuthorities []string `yaml:"certificate_authorities"`
	PublicFields           []string `yaml:"public_fields"`
}

var (
	credentialCatalog  = mustLoadCredentialFileCatalog(config.ReadEmbedded)
	credentialRules    = pathglob.Compile(anywhere(credentialCatalog.credentials()))
	notCredentialRules = pathglob.Compile(anywhere(credentialCatalog.exemptions()))
	keyStoreRules      = pathglob.Compile(anywhere(credentialCatalog.KeyStores))
	keyRules           = pathglob.Compile(anywhere(credentialCatalog.PrivateKeys))
	publicKeyRules     = pathglob.Compile(anywhere(credentialCatalog.PublicKeys))
	authorityRules     = pathglob.Compile(anywhere(credentialCatalog.CertificateAuthorities))
)

// mustLoadCredentialFileCatalog reads the embedded catalog. It cannot be
// overlaid, so a failure is a build defect and stops the process.
func mustLoadCredentialFileCatalog(read func(config.Rel) ([]byte, error)) credentialFileCatalog {
	raw, err := read(config.CredentialFiles)
	var catalog credentialFileCatalog
	if err == nil {
		catalog, err = parseCredentialFileCatalog(raw)
	}
	if err != nil {
		panic(fmt.Sprintf("protectedpath: credential-file catalog: %v", err))
	}
	return catalog
}

func parseCredentialFileCatalog(raw []byte) (credentialFileCatalog, error) {
	var catalog credentialFileCatalog
	if err := config.DecodeYAML(raw, &catalog); err != nil {
		return credentialFileCatalog{}, err
	}
	if catalog.Version != 1 {
		return credentialFileCatalog{}, fmt.Errorf("version %d is not supported", catalog.Version)
	}
	for block, entries := range map[string][]string{
		"private_keys": catalog.PrivateKeys, "key_stores": catalog.KeyStores, "credentials": catalog.Credentials,
		"tool_settings": catalog.ToolSettings, "examples": catalog.Examples, "public_keys": catalog.PublicKeys,
		"source_endings": catalog.SourceEndings, "certificate_authorities": catalog.CertificateAuthorities,
		"public_fields": catalog.PublicFields,
	} {
		if len(entries) == 0 {
			return credentialFileCatalog{}, fmt.Errorf("%s needs entries", block)
		}
		for _, entry := range entries {
			if _, err := path.Match(entry, ""); err != nil || entry == "" || strings.TrimSpace(entry) != entry || strings.ToLower(entry) != entry {
				return credentialFileCatalog{}, fmt.Errorf("%s: %q must be a lowercase pattern without padding", block, entry)
			}
		}
	}
	return catalog, nil
}

func (c credentialFileCatalog) credentials() []string {
	return slices.Concat(c.PrivateKeys, c.KeyStores, c.Credentials, c.ToolSettings)
}

func (c credentialFileCatalog) exemptions() []string {
	globs := slices.Concat(c.Examples, c.PublicKeys, c.CertificateAuthorities)
	for _, ending := range c.SourceEndings {
		globs = append(globs, "id_*"+ending)
	}
	return globs
}

// anywhere matches entries in every folder.
func anywhere(entries []string) []string {
	globs := make([]string, len(entries))
	for i, entry := range entries {
		globs[i] = "**/" + entry
	}
	return globs
}

// CredentialNames returns the globs of one group.
func CredentialNames(group CredentialGroup) ([]string, error) {
	switch group {
	case PrivateKeys:
		return slices.Concat(credentialCatalog.PrivateKeys, credentialCatalog.KeyStores), nil
	case Credentials:
		return slices.Clone(credentialCatalog.Credentials), nil
	}
	return nil, fmt.Errorf("credential file group %q is not one of %s, %s", group, PrivateKeys, Credentials)
}

// HeldCredentialFile reports whether the file at path asks before it is read
// because its name matches glob, one of CredentialNames. A folder never does,
// and a file named like a key says itself whether it holds one.
func HeldCredentialFile(glob, path string) bool {
	rel, ok := normalizeCredentialRel(path)
	if !ok || !pathglob.Match("**/"+glob, strings.ToLower(rel)) {
		return false
	}
	cand := pathglob.PrepareCandidate(strings.ToLower(rel))
	if publicKeyRules.MatchCandidate(cand) {
		return StoresPrivateKey(path)
	}
	if !IsCredentialFile(path) || isFolder(path) {
		return false
	}
	return !keyRules.MatchCandidate(cand) || !StoresOnlyPublicBlocks(path)
}

// IsPublicCredentialField reports a JSON key whose value is no credential.
func IsPublicCredentialField(key string) bool {
	return slices.Contains(credentialCatalog.PublicFields, key)
}

// IsCredentialFile reports whether a path holds credentials, in any letter case.
func IsCredentialFile(path string) bool {
	cand, ok := prepareCredentialCandidate(path)
	return ok && credentialRules.MatchCandidate(cand) && !notCredentialRules.MatchCandidate(cand)
}

// AsksWhenWritten reports whether changing a path needs a person: it holds
// credentials, or decides which certificate authorities a program trusts.
func AsksWhenWritten(path string) bool {
	cand, ok := prepareCredentialCandidate(path)
	return ok && (authorityRules.MatchCandidate(cand) ||
		credentialRules.MatchCandidate(cand) && !notCredentialRules.MatchCandidate(cand))
}

// IsKeyStore reports a binary store whose values the host cannot read.
func IsKeyStore(path string) bool {
	cand, ok := prepareCredentialCandidate(path)
	return ok && keyStoreRules.MatchCandidate(cand)
}

// HoldsCredentials reports whether content delivered from a file counts as
// credentials: the file's name decides, except where a key file shows that it
// is a certificate or public key.
func HoldsCredentials(path, content string) bool {
	cand, ok := prepareCredentialCandidate(path)
	switch {
	case !ok:
		return false
	case publicKeyRules.MatchCandidate(cand):
		return HoldsPrivateKey(content)
	case !IsCredentialFile(path):
		return false
	}
	return !keyRules.MatchCandidate(cand) || !OnlyPublicBlocks(content)
}

// IsPublicKeyFile reports a name used for the public half of a key pair. Its
// content decides whether that is true: see StoresPrivateKey.
func IsPublicKeyFile(path string) bool {
	cand, ok := prepareCredentialCandidate(path)
	return ok && publicKeyRules.MatchCandidate(cand)
}

// MayHoldReadableCredentials reports whether a path's content has to be read to
// register its values.
func MayHoldReadableCredentials(path string) bool {
	return IsPublicKeyFile(path) || IsCredentialFile(path) && !IsKeyStore(path)
}

func prepareCredentialCandidate(path string) (pathglob.Candidate, bool) {
	rel, ok := normalizeCredentialRel(path)
	if !ok {
		return pathglob.Candidate{}, false
	}
	return pathglob.PrepareCandidate(strings.ToLower(rel)), true
}

func normalizeCredentialRel(path string) (string, bool) {
	rel := filepath.ToSlash(strings.TrimSpace(path))
	if strings.HasPrefix(rel, "@") {
		// A root-qualified path ("@web/.env") names the same repo-relative file.
		idx := strings.Index(rel, "/")
		if idx <= 0 {
			return "", false
		}
		rel = rel[idx+1:]
	}
	rel = strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+rel)), "/")
	if rel == "" || rel == "." {
		return "", false
	}
	return rel, true
}

// MatchPathGlobs matches a repository-relative, root-qualified, or absolute
// path against slash globs.
func MatchPathGlobs(patterns []string, path string) bool {
	rel, ok := normalizeCredentialRel(path)
	if !ok {
		return false
	}
	for _, pattern := range patterns {
		if pathglob.Match(pattern, rel) {
			return true
		}
	}
	return false
}
