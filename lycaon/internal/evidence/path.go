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
	// Areas are the session's own folders. A file in them has its @scratch or
	// @output address as its key, also where a worker recorded its absolute path.
	Areas projectroot.SessionAreas
	// Checkout holds the folders of Roots as the session has them when it works in
	// its own copy. Their IDs and labels are those of Roots.
	Checkout []projectroot.RootRef
}

// Present are the roots under which the session's files are now.
func (r CitationRoots) Present() CitationRoots {
	if len(r.Checkout) > 0 {
		r.Roots, r.ProjectDir = r.Checkout, ""
	}
	return r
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

func isWindowsDriveKey(key string) bool {
	return len(key) >= 2 && key[1] == ':'
}

// FolderOfKey is the ledger key of the folder that holds key. The active root is
// ".", another root or session folder its label. Above these there is none.
func FolderOfKey(key string) string {
	if key == "" || key == "." || key == "/" ||
		(strings.HasPrefix(key, "@") && !strings.Contains(key, "/")) ||
		(isWindowsDriveKey(key) && (len(key) == 2 || (len(key) == 3 && key[2] == '/'))) {
		return ""
	}
	return path.Dir(key)
}

// KeyInFolder is the path inside folder of the file or folder that key names.
func KeyInFolder(folder, key string) (string, bool) {
	if folder == "." {
		if key == "" || key == "." || strings.HasPrefix(key, "@") || strings.HasPrefix(key, "/") || isWindowsDriveKey(key) {
			return "", false
		}
		return key, true
	}
	if folder == "" {
		return "", false
	}
	prefix := folder
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	rel, ok := strings.CutPrefix(key, prefix)
	if !ok || rel == "" {
		return "", false
	}
	return rel, true
}

// NormalizeCitationPath maps a citation token to a repo-relative path using sandbox jail rules.
func NormalizeCitationPath(projectDir, token string) (string, bool) {
	_, rel, ok := ResolveCitationAbs(projectDir, token)
	return rel, ok
}

// ResolveCitationAbs resolves a citation inside the project boundary.
func ResolveCitationAbs(projectDir, token string) (absPath, relPath string, ok bool) {
	return ResolveRecordedAbs(strings.TrimSpace(projectDir), NormalizeLedgerPath(token))
}

// ResolveRecordedAbs checks an existing file address or a proposed destination
// inside the same boundary without rewriting its name as a citation.
func ResolveRecordedAbs(projectDir, token string) (absPath, relPath string, ok bool) {
	if token == "" || strings.ContainsRune(token, 0) || sandbox.HasParentTraversal(token) {
		return "", "", false
	}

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

// LedgerPathKey returns the key under which byPath holds token, or "" when
// byPath holds no spelling of it. Keys are spelled by CustodyKey, the function
// the ledger writer keys records with; a nil or empty byPath holds nothing.
func LedgerPathKey(roots CitationRoots, token string, byPath map[string][]string) string {
	token = NormalizeLedgerPath(token)
	if token == "" || len(byPath) == 0 {
		return ""
	}
	held := func(key string) bool { return key != "" && len(byPath[key]) > 0 }
	if sandbox.HasParentTraversal(token) {
		// Lexical-only lookup against already-observed ledger keys; never passed
		// to ResolveCitationAbs, ResolveCitationFile, or any filesystem check.
		if cleaned, ok := lexicalRootContainedPath(token); ok && held(cleaned) {
			return cleaned
		}
		return ""
	}
	if held(token) {
		return token
	}
	if key := CustodyKey(roots, token); held(key) {
		return key
	}
	if strings.HasPrefix(token, "@") || len(roots.Roots) <= 1 {
		return ""
	}
	// A bare path may belong to any attached root, and a record may have been
	// keyed at another session folder: try each root's spelling at its own
	// folder and at the current one.
	for _, r := range roots.Roots {
		at := roots
		at.ActiveRootID = r.ID
		id := ResolvePathIdentity(at, token)
		if id.RootID == "" {
			continue
		}
		for _, folder := range []string{r.ID, roots.ActiveRootID} {
			if key := NormalizeLedgerPath(projectroot.DisplayPath(roots.Roots, folder, id.RootID, id.ScopeRel)); held(key) {
				return key
			}
		}
	}
	return ""
}

// ResolvePathKey spells token for resolution: the key byPath holds for it, else
// its writer spelling, so an unobserved citation still names its path.
func ResolvePathKey(roots CitationRoots, token string, byPath map[string][]string) string {
	if key := LedgerPathKey(roots, token, byPath); key != "" {
		return key
	}
	return NormalizeResolvePath(roots, token)
}

// ResolveCitationFile finds an openable file across configured roots and the
// session's own folders.
func ResolveCitationFile(roots CitationRoots, token string) (absPath, displayPath string, ok bool) {
	token = NormalizeLedgerPath(token)
	if token == "" || sandbox.HasParentTraversal(token) {
		return "", "", false
	}
	if area, rel, own := projectroot.SessionAddress(token); own {
		abs := AreaPath(roots.Areas, token)
		info, err := os.Stat(abs)
		return abs, sessionFileAddress(area, rel), err == nil && info.Mode().IsRegular()
	}
	try := func(resolutionRootID string) (string, string, bool) {
		ctx := roots
		ctx.ActiveRootID = resolutionRootID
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

// IsOpenablePath reports file resolution and returns nil when no check is possible,
// as for a file in a session's own folders when roots do not name them.
func IsOpenablePath(roots CitationRoots, pathQuery string) *bool {
	pathQuery = strings.TrimSpace(pathQuery)
	if pathQuery == "" {
		return nil
	}
	if _, _, own := projectroot.SessionAddress(pathQuery); own {
		if roots.Areas == (projectroot.SessionAreas{}) {
			return nil
		}
		_, _, openable := ResolveCitationFile(roots, pathQuery)
		return &openable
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
