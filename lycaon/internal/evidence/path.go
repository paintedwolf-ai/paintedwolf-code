package evidence

import (
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
)

var groundingBoundary = sandbox.NewBoundary(sandbox.Config{
	ProjectRootRequired: true,
	RejectSymlinkEscape: true,
}, nil)

// CitationRoots maps citation tokens to ledger display paths.
type CitationRoots struct {
	Roots        []projectroot.RootRef
	ActiveRootID string
	// ProjectDir is used when Roots is empty.
	ProjectDir string
}

// VisibleRootIDs returns the set of currently visible non-outside project root IDs.
func (r CitationRoots) VisibleRootIDs() map[string]bool {
	out := make(map[string]bool, len(r.Roots))
	for _, root := range r.Roots {
		if !root.Outside {
			if id := strings.TrimSpace(root.ID); id != "" {
				out[id] = true
			}
		}
	}
	return out
}

// NormalizeLedgerPath is the ByPath key for a path token. Folds \ to /.
func NormalizeLedgerPath(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	return strings.TrimPrefix(strings.ReplaceAll(token, `\`, "/"), "./")
}

// NormalizeCitationPath maps a citation token to a repo-relative path using sandbox jail rules.
func NormalizeCitationPath(projectDir, token string) (string, bool) {
	_, rel, ok := ResolveCitationAbs(projectDir, token)
	return rel, ok
}

// ResolveCitationAbs resolves a citation inside the project boundary.
func ResolveCitationAbs(projectDir, token string) (absPath, relPath string, ok bool) {
	token = NormalizeLedgerPath(token)
	if token == "" || sandbox.HasParentTraversal(token) {
		return "", "", false
	}

	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return "", "", false
	}

	abs, err := groundingBoundary.ResolveAbs(projectDir, token)
	if err != nil {
		return "", "", false
	}
	root, err := groundingBoundary.ResolveAbs(projectDir, ".")
	if err != nil {
		return "", "", false
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", "", false
	}
	return abs, rel, true
}

// lexicalRootContainedPath cleans a relative citation path lexically if and only if
// every prefix stays within the project root and the cleaned result is a relative
// path with no parent traversal. It never touches the filesystem.
func lexicalRootContainedPath(token string) (string, bool) {
	if token == "" || strings.HasPrefix(token, "/") || strings.HasPrefix(token, `\`) || strings.HasPrefix(token, "@") {
		return "", false
	}
	if len(token) >= 2 && token[1] == ':' {
		return "", false
	}
	depth := 0
	for _, seg := range strings.Split(token, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			depth--
			if depth < 0 {
				return "", false
			}
		default:
			depth++
		}
	}
	cleaned := path.Clean(token)
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "/") || sandbox.HasParentTraversal(cleaned) {
		return "", false
	}
	return cleaned, true
}

// LedgerPathKey prefers an observed key for a citation token.
func LedgerPathKey(roots CitationRoots, token string, byPath map[string][]string) string {
	token = NormalizeLedgerPath(token)
	if token == "" {
		return ""
	}
	if sandbox.HasParentTraversal(token) {
		// Lexical-only lookup against already-observed ledger keys; never passed
		// to ResolveCitationAbs, ResolveCitationFile, or any filesystem check.
		if byPath != nil {
			if cleaned, ok := lexicalRootContainedPath(token); ok && len(byPath[cleaned]) > 0 {
				return cleaned
			}
		}
		return ""
	}
	if byPath != nil {
		if len(byPath[token]) > 0 {
			return token
		}
	}
	if key, ok := qualifyCitationToken(roots, token); ok {
		if byPath == nil || len(byPath[key]) > 0 {
			return key
		}
		// Bare paths may belong to any configured root. Check each root's
		// bare spelling and its session-folder display spelling, so keys
		// stored under any session folder match at the current one.
		if !strings.HasPrefix(token, "@") && len(roots.Roots) > 1 {
			for _, r := range roots.Roots {
				scan := CitationRoots{Roots: roots.Roots, ActiveRootID: r.ID, ProjectDir: roots.ProjectDir}
				if key2, ok2 := qualifyCitationToken(scan, token); ok2 && len(byPath[key2]) > 0 {
					return key2
				}
				if abs, root, err := projectroot.ResolveAbs(scan.Roots, r.ID, token); err == nil && !root.External {
					display := projectroot.DisplayPath(roots.Roots, roots.ActiveRootID, root.ID, projectroot.ScopeRel(root, abs))
					if display != "" && len(byPath[display]) > 0 {
						return display
					}
				}
			}
		}
		return key
	}
	if byPath != nil {
		return ""
	}
	return token
}

func qualifyCitationToken(roots CitationRoots, token string) (string, bool) {
	if len(roots.Roots) > 0 {
		abs, root, err := projectroot.ResolveAbs(roots.Roots, roots.ActiveRootID, token)
		if err != nil {
			return "", false
		}
		return projectroot.Qualify(roots.Roots, roots.ActiveRootID, root, abs), true
	}
	if rel, ok := NormalizeCitationPath(roots.ProjectDir, token); ok {
		return rel, true
	}
	return "", false
}

// ResolveCitationFile finds an openable file across configured roots.
func ResolveCitationFile(roots CitationRoots, token string) (absPath, displayPath string, ok bool) {
	token = NormalizeLedgerPath(token)
	if token == "" || sandbox.HasParentTraversal(token) {
		return "", "", false
	}
	try := func(resolutionRootID string) (string, string, bool) {
		ctx := CitationRoots{Roots: roots.Roots, ActiveRootID: resolutionRootID, ProjectDir: roots.ProjectDir}
		var abs string
		var display string
		if len(ctx.Roots) > 0 {
			resolved, root, err := projectroot.ResolveAbs(ctx.Roots, ctx.ActiveRootID, token)
			if err != nil {
				return "", "", false
			}
			abs = resolved
			// Display follows the session folder, not the resolution root:
			// bare off the session's active root, @label-qualified otherwise.
			display = projectroot.Qualify(ctx.Roots, roots.ActiveRootID, root, abs)
		} else {
			var rel string
			var ok bool
			abs, rel, ok = ResolveCitationAbs(ctx.ProjectDir, token)
			if !ok {
				return "", "", false
			}
			display = rel
		}
		info, err := os.Stat(abs)
		if err != nil || !info.Mode().IsRegular() {
			return "", "", false
		}
		return abs, display, true
	}
	if abs, display, ok := try(roots.ActiveRootID); ok {
		return abs, display, true
	}
	if strings.HasPrefix(token, "@") || len(roots.Roots) <= 1 {
		return "", "", false
	}
	for _, r := range roots.Roots {
		if abs, display, ok := try(r.ID); ok {
			return abs, display, true
		}
	}
	return "", "", false
}

// IsOpenablePath reports file resolution and returns nil when no check is possible.
func IsOpenablePath(roots CitationRoots, pathQuery string) *bool {
	pathQuery = strings.TrimSpace(pathQuery)
	if pathQuery == "" {
		return nil
	}
	if len(roots.Roots) > 0 {
		if _, _, ok := ResolveCitationFile(roots, pathQuery); ok {
			b := true
			return &b
		}
		b := false
		return &b
	}
	projectDir := strings.TrimSpace(roots.ProjectDir)
	if projectDir == "" {
		return nil
	}
	abs, _, ok := ResolveCitationAbs(projectDir, pathQuery)
	if !ok {
		b := false
		return &b
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		b := false
		return &b
	}
	b := true
	return &b
}

// SplitPathLineToken splits a positive line suffix from a path token.
func SplitPathLineToken(raw string) (path string, line int, ok bool) {
	i := strings.LastIndex(raw, ":")
	if i <= 0 {
		return "", 0, false
	}
	lineStr := raw[i+1:]
	if lineStr == "" {
		return "", 0, false
	}
	for _, c := range lineStr {
		if c < '0' || c > '9' {
			return "", 0, false
		}
	}
	n, err := strconv.Atoi(lineStr)
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return raw[:i], n, true
}
