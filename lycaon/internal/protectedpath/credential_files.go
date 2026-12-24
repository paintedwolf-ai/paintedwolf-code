package protectedpath

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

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
	Version      int      `yaml:"version"`
	PrivateKeys  []string `yaml:"private_keys"`
	Credentials  []string `yaml:"credentials"`
	ToolSettings []string `yaml:"tool_settings"`
	Folders      []string `yaml:"folders"`
	Public       []string `yaml:"public"`
	PublicFields []string `yaml:"public_fields"`
}

var (
	credentialCatalog           = mustLoadCredentialFileCatalog(config.ReadEmbedded)
	staticRuleSetCompilations   atomic.Int64
	compiledCredentialFiles     = compileStaticCredentialRules(credentialCatalog.fileGlobs())
	compiledPublicCredentialSet = compileStaticCredentialRules(anywhere(credentialCatalog.Public))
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
	if len(catalog.PrivateKeys) == 0 || len(catalog.Credentials) == 0 {
		return credentialFileCatalog{}, fmt.Errorf("private_keys and credentials need names")
	}
	for _, name := range slices.Concat(catalog.PrivateKeys, catalog.Credentials, catalog.ToolSettings) {
		if strings.Contains(name, "/") {
			return credentialFileCatalog{}, fmt.Errorf("name %q is a path", name)
		}
	}
	for _, glob := range append(catalog.fileGlobs(), anywhere(catalog.Public)...) {
		if _, err := path.Match(glob, ""); err != nil || glob == "" || glob == "**/" || strings.TrimSpace(glob) != glob || strings.ToLower(glob) != glob {
			return credentialFileCatalog{}, fmt.Errorf("glob %q must be a lowercase pattern without padding", glob)
		}
	}
	return catalog, nil
}

func (c credentialFileCatalog) fileGlobs() []string {
	return append(anywhere(slices.Concat(c.PrivateKeys, c.Credentials, c.ToolSettings)), c.Folders...)
}

// anywhere matches names in every folder.
func anywhere(names []string) []string {
	globs := make([]string, len(names))
	for i, name := range names {
		globs[i] = "**/" + name
	}
	return globs
}

// CredentialNames returns the basename globs of one group.
func CredentialNames(group CredentialGroup) ([]string, error) {
	switch group {
	case PrivateKeys:
		return slices.Clone(credentialCatalog.PrivateKeys), nil
	case Credentials:
		return slices.Clone(credentialCatalog.Credentials), nil
	}
	return nil, fmt.Errorf("credential file group %q is not one of %s, %s", group, PrivateKeys, Credentials)
}

// MatchesCredentialName reports whether a file's basename matches one glob from
// CredentialNames and the file is not public.
func MatchesCredentialName(glob, file string) bool {
	rel, ok := normalizeCredentialRel(file)
	if !ok {
		return false
	}
	folded := strings.ToLower(rel)
	return pathglob.Match(glob, path.Base(folded)) && !compiledPublicCredentialSet.MatchCandidate(pathglob.PrepareCandidate(folded))
}

// PublicCredentialFields returns the JSON keys whose values are no credential.
func PublicCredentialFields() []string { return slices.Clone(credentialCatalog.PublicFields) }

// IsPublicCredentialField reports a JSON key whose value is no credential.
func IsPublicCredentialField(key string) bool {
	return slices.Contains(credentialCatalog.PublicFields, key)
}

func compileStaticCredentialRules(patterns []string) pathglob.RuleSet {
	staticRuleSetCompilations.Add(1)
	return pathglob.Compile(patterns)
}

// IsCredentialFile reports whether a path holds credentials, in any letter case.
func IsCredentialFile(path string) bool {
	cand, ok := prepareCredentialCandidate(path)
	if !ok {
		return false
	}
	return compiledCredentialFiles.MatchCandidate(cand) && !compiledPublicCredentialSet.MatchCandidate(cand)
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
