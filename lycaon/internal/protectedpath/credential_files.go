package protectedpath

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// credentialFileCatalog is the bundled credential-file catalog.
type credentialFileCatalog struct {
	Version   int      `yaml:"version"`
	Files     []string `yaml:"files"`
	Templates []string `yaml:"templates"`
}

var (
	credentialFileGlobs, credentialTemplateGlobs = mustLoadCredentialFileCatalog(config.ReadEmbedded)
	staticRuleSetCompilations                    atomic.Int64
	compiledCredentialFiles                      = compileStaticCredentialRules(credentialFileGlobs)
	compiledCredentialTemplates                  = compileStaticCredentialRules(credentialTemplateGlobs)
)

// mustLoadCredentialFileCatalog reads the embedded catalog. It cannot be
// overlaid, so a failure is a build defect and stops the process.
func mustLoadCredentialFileCatalog(read func(config.Rel) ([]byte, error)) (files, templates []string) {
	raw, err := read(config.CredentialFiles)
	if err == nil {
		files, templates, err = parseCredentialFileCatalog(raw)
	}
	if err != nil {
		panic(fmt.Sprintf("protectedpath: credential-file catalog: %v", err))
	}
	return files, templates
}

func parseCredentialFileCatalog(raw []byte) (files, templates []string, err error) {
	var catalog credentialFileCatalog
	if err := config.DecodeYAML(raw, &catalog); err != nil {
		return nil, nil, err
	}
	if catalog.Version != 1 {
		return nil, nil, fmt.Errorf("version %d is not supported", catalog.Version)
	}
	if len(catalog.Files) == 0 {
		return nil, nil, fmt.Errorf("no credential file globs")
	}
	for _, glob := range append(slices.Clone(catalog.Files), catalog.Templates...) {
		if strings.TrimSpace(glob) != glob || glob == "" {
			return nil, nil, fmt.Errorf("glob %q is empty or padded", glob)
		}
	}
	return catalog.Files, catalog.Templates, nil
}

func compileStaticCredentialRules(patterns []string) pathglob.RuleSet {
	staticRuleSetCompilations.Add(1)
	return pathglob.Compile(patterns)
}

// IsCredentialFile reports whether a path holds credentials.
func IsCredentialFile(path string) bool {
	cand, ok := prepareCredentialCandidate(path)
	if !ok {
		return false
	}
	return compiledCredentialFiles.MatchCandidate(cand) && !compiledCredentialTemplates.MatchCandidate(cand)
}

// IsCredentialTemplate reports whether a path names a value-free example of a
// credential file.
func IsCredentialTemplate(path string) bool {
	cand, ok := prepareCredentialCandidate(path)
	return ok && compiledCredentialTemplates.MatchCandidate(cand)
}

func prepareCredentialCandidate(path string) (pathglob.Candidate, bool) {
	rel, ok := normalizeCredentialRel(path)
	if !ok {
		return pathglob.Candidate{}, false
	}
	return pathglob.PrepareCandidate(rel), true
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
