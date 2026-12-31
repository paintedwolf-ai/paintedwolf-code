package sourcecatalog

import (
	"os"
	"strings"
	"time"
)

// EntryKind classifies a cataloged entry from positively observed columns under
// a valid parent observation. An omitted regular bit never proves a directory
// or symlink.
type EntryKind uint8

const (
	EntryKindUnknown EntryKind = iota
	EntryKindRegular
	EntryKindDir
	EntryKindSymlink
	EntryKindOther
)

func (k EntryKind) String() string {
	switch k {
	case EntryKindRegular:
		return "regular"
	case EntryKindDir:
		return "dir"
	case EntryKindSymlink:
		return "symlink"
	case EntryKindOther:
		return "other"
	default:
		return "unknown"
	}
}

const specialFileModeMask = os.ModeNamedPipe | os.ModeSocket | os.ModeDevice | os.ModeCharDevice | os.ModeIrregular

// DeriveEntryKind derives EntryKind strictly from positive observed columns
// under a valid parent observation.
func DeriveEntryKind(regular, isDir, isSymlink bool, mode uint32, parentObserved bool) EntryKind {
	if !parentObserved {
		return EntryKindUnknown
	}
	if isSymlink {
		return EntryKindSymlink
	}
	if regular {
		return EntryKindRegular
	}
	if isDir {
		return EntryKindDir
	}
	if mode != 0 && os.FileMode(mode)&specialFileModeMask != 0 {
		return EntryKindOther
	}
	return EntryKindUnknown
}

// PathCandidate is one byte-preserving catalog candidate for command search.
type PathCandidate struct {
	RootID        string
	Path          string
	Name          string
	Parent        string
	Depth         int
	Kind          EntryKind
	TargetIsDir   bool
	Hidden        bool
	AgentMetadata bool
	Size          int64
	Mode          uint32
	Modified      time.Time
	Refused       string
}

// CompareTraversalOrder compares two root-relative paths by component-wise
// unsigned byte order (pre-order directory traversal: parents precede their
// descendants, and sibling components compare by unsigned bytes).
func CompareTraversalOrder(a, b string) int {
	a = trimTraversalRoot(a)
	b = trimTraversalRoot(b)
	for {
		if a == "" {
			if b == "" {
				return 0
			}
			return -1
		}
		if b == "" {
			return 1
		}
		var ca, cb string
		if i := strings.IndexByte(a, '/'); i >= 0 {
			ca, a = a[:i], a[i+1:]
		} else {
			ca, a = a, ""
		}
		if i := strings.IndexByte(b, '/'); i >= 0 {
			cb, b = b[:i], b[i+1:]
		} else {
			cb, b = b, ""
		}
		if cmp := strings.Compare(ca, cb); cmp != 0 {
			return cmp
		}
	}
}

func trimTraversalRoot(p string) string {
	if p == "" || p == "." {
		return ""
	}
	return strings.TrimPrefix(p, "./")
}

// PathCandidateQuery describes necessary-condition narrowing over the catalog.
// Callers always run their own final glob, type, visibility, and fuzzy checks.
type PathCandidateQuery struct {
	Scope                       FileScope
	SubtreePrefix               string
	MinDepth                    int
	MaxDepth                    int
	HasMaxDepth                 bool
	Kinds                       []EntryKind
	BasenameExact               string
	BasenameExactCaseSensitive  bool
	BasenamePrefix              string
	BasenamePrefixCaseSensitive bool
	RequiredLiterals            []string
	LiteralsCaseSensitive       bool
	Subsequence                 string
	SubsequenceCaseSensitive    bool
	FollowSymlinks              bool
	Unrepresentable             bool
	PageSize                    int
}

// PathCandidateStats tracks measured query work separately from catalog pass counters.
type PathCandidateStats struct {
	QueryRowsExamined   int64
	QueryRowsProbed     int64
	QueryRowsReturned   int64
	FrontierScopes      int64
	FrontierVisits      int64
	SubtreeCountQueries int64
	PeakBuffered        int
}

type compiledCandidateQuery struct {
	scope            FileScope
	subtree          string
	minDepth         int
	maxDepth         int
	hasMaxDepth      bool
	kinds            map[EntryKind]struct{}
	kindClause       string
	predicateClauses []string
	predicateArgs    []any
	selective        bool
	provenExclusion  bool
	pageSize         int

	// Compiled Go-side necessary-condition filters used when streaming DFS
	// handles broad selective queries without unbounded buffering.
	basenameExact            string
	basenameExactFold        bool
	basenamePrefix           string
	basenamePrefixFold       bool
	requiredLiterals         []string
	literalsFold             bool
	subsequence              string
	subsequenceCaseSensitive bool
}

func compilePathCandidateQuery(q PathCandidateQuery) compiledCandidateQuery {
	pageSize := q.PageSize
	if pageSize <= 0 || pageSize > TreeFilePageLimit {
		pageSize = TreeFilePageLimit
	}
	c := compiledCandidateQuery{
		scope:           q.Scope,
		subtree:         normalizeDir(q.SubtreePrefix),
		minDepth:        q.MinDepth,
		maxDepth:        q.MaxDepth,
		hasMaxDepth:     q.HasMaxDepth || q.MaxDepth > 0,
		provenExclusion: !q.Unrepresentable,
		pageSize:        pageSize,
	}
	if len(q.Kinds) > 0 {
		c.kinds = make(map[EntryKind]struct{}, len(q.Kinds))
		var arms []string
		for _, k := range q.Kinds {
			c.kinds[k] = struct{}{}
		}
		if _, ok := c.kinds[EntryKindRegular]; ok {
			arms = append(arms, "(regular=1 AND symlink=0)")
		}
		if _, ok := c.kinds[EntryKindDir]; ok {
			arms = append(arms, "(is_dir=1 AND symlink=0)")
		}
		if _, ok := c.kinds[EntryKindSymlink]; ok {
			arms = append(arms, "(symlink=1)")
		}
		if _, ok := c.kinds[EntryKindOther]; ok {
			arms = append(arms, "(regular=0 AND is_dir=0 AND symlink=0)")
		}
		if _, ok := c.kinds[EntryKindUnknown]; ok {
			arms = append(arms, "(regular=0 AND is_dir=0 AND symlink=0)")
		}
		// Never exclude unknown-kind rows lacking positive kind evidence.
		arms = append(arms, "(regular=0 AND is_dir=0 AND symlink=0 AND mode=0)")
		c.kindClause = "(" + strings.Join(arms, " OR ") + ")"
	}
	c.compileNamePredicates(q)
	c.compileLiteralPredicates(q)
	c.compileSubsequencePredicate(q)
	return c
}

func (c *compiledCandidateQuery) compileNamePredicates(q PathCandidateQuery) {
	if q.BasenameExact != "" {
		if q.BasenameExactCaseSensitive {
			c.predicateClauses = append(c.predicateClauses, "name=?")
			c.predicateArgs = append(c.predicateArgs, q.BasenameExact)
			c.basenameExact = q.BasenameExact
			c.selective = true
		} else if isASCII(q.BasenameExact) {
			folded := strings.ToLower(q.BasenameExact)
			c.predicateClauses = append(c.predicateClauses, "(search_name=? OR length(CAST(name AS BLOB))>length(name))")
			c.predicateArgs = append(c.predicateArgs, folded)
			c.basenameExact = folded
			c.basenameExactFold = true
			c.selective = true
		} else {
			c.provenExclusion = false
		}
	}
	if q.BasenamePrefix != "" {
		if q.BasenamePrefixCaseSensitive {
			c.predicateClauses = append(c.predicateClauses, "name GLOB ?")
			c.predicateArgs = append(c.predicateArgs, pathGlobLiteral(q.BasenamePrefix)+"*")
			c.basenamePrefix = q.BasenamePrefix
			c.selective = true
		} else if isASCII(q.BasenamePrefix) {
			folded := strings.ToLower(q.BasenamePrefix)
			c.predicateClauses = append(c.predicateClauses, "(search_name GLOB ? OR length(CAST(name AS BLOB))>length(name))")
			c.predicateArgs = append(c.predicateArgs, pathGlobLiteral(folded)+"*")
			c.basenamePrefix = folded
			c.basenamePrefixFold = true
			c.selective = true
		} else {
			c.provenExclusion = false
		}
	}
}

func (c *compiledCandidateQuery) compileLiteralPredicates(q PathCandidateQuery) {
	c.literalsFold = !q.LiteralsCaseSensitive
	for _, lit := range q.RequiredLiterals {
		if lit == "" {
			continue
		}
		if q.LiteralsCaseSensitive {
			c.predicateClauses = append(c.predicateClauses, "instr(path,?)>0")
			c.predicateArgs = append(c.predicateArgs, lit)
			c.requiredLiterals = append(c.requiredLiterals, lit)
			c.selective = true
		} else if isASCII(lit) {
			folded := strings.ToLower(lit)
			c.predicateClauses = append(c.predicateClauses, "(instr(search_path,?)>0 OR length(CAST(path AS BLOB))>length(path))")
			c.predicateArgs = append(c.predicateArgs, folded)
			c.requiredLiterals = append(c.requiredLiterals, folded)
			c.selective = true
		} else {
			c.provenExclusion = false
		}
	}
}

func (c *compiledCandidateQuery) compileSubsequencePredicate(q PathCandidateQuery) {
	if q.Subsequence == "" {
		return
	}
	if !isASCII(q.Subsequence) || len(q.Subsequence) > 64 {
		c.provenExclusion = false
		return
	}
	sub := q.Subsequence
	if !q.SubsequenceCaseSensitive {
		sub = strings.ToLower(sub)
	}
	var pattern strings.Builder
	pattern.Grow(len(sub)*3 + 1)
	pattern.WriteByte('*')
	for i := range len(sub) {
		ch := sub[i]
		if ch == '*' || ch == '?' || ch == '[' {
			pattern.WriteByte('[')
			pattern.WriteByte(ch)
			pattern.WriteByte(']')
		} else {
			pattern.WriteByte(ch)
		}
		pattern.WriteByte('*')
	}
	if q.SubsequenceCaseSensitive {
		c.predicateClauses = append(c.predicateClauses, "path GLOB ?")
	} else {
		c.predicateClauses = append(c.predicateClauses, "(search_path GLOB ? OR length(CAST(path AS BLOB))>length(path))")
	}
	c.predicateArgs = append(c.predicateArgs, pattern.String())
	c.subsequence = sub
	c.subsequenceCaseSensitive = q.SubsequenceCaseSensitive
	c.selective = true
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func (c compiledCandidateQuery) matchesCandidate(cand PathCandidate) bool {
	if c.scope.Audience != HumanAudience && cand.AgentMetadata {
		return false
	}
	if !c.scope.IncludeHidden && cand.Hidden {
		return false
	}
	if c.minDepth > 0 && cand.Depth < c.minDepth {
		return false
	}
	if c.hasMaxDepth && cand.Depth > c.maxDepth {
		return false
	}
	if len(c.kinds) > 0 && cand.Kind != EntryKindUnknown {
		if _, ok := c.kinds[cand.Kind]; !ok {
			return false
		}
	}
	return c.matchesSelective(cand)
}

func (c compiledCandidateQuery) matchesSelective(cand PathCandidate) bool {
	if c.basenameExact != "" {
		if c.basenameExactFold {
			if isASCII(cand.Name) && strings.ToLower(cand.Name) != c.basenameExact {
				return false
			}
		} else if cand.Name != c.basenameExact {
			return false
		}
	}
	if c.basenamePrefix != "" {
		if c.basenamePrefixFold {
			if isASCII(cand.Name) && !strings.HasPrefix(strings.ToLower(cand.Name), c.basenamePrefix) {
				return false
			}
		} else if !strings.HasPrefix(cand.Name, c.basenamePrefix) {
			return false
		}
	}
	if len(c.requiredLiterals) > 0 {
		if c.literalsFold {
			if isASCII(cand.Path) {
				target := strings.ToLower(cand.Path)
				for _, lit := range c.requiredLiterals {
					if !strings.Contains(target, lit) {
						return false
					}
				}
			}
		} else {
			for _, lit := range c.requiredLiterals {
				if !strings.Contains(cand.Path, lit) {
					return false
				}
			}
		}
	}
	if c.subsequence != "" {
		if !c.subsequenceCaseSensitive {
			if isASCII(cand.Path) && !hasSubsequence(strings.ToLower(cand.Path), c.subsequence) {
				return false
			}
		} else if !hasSubsequence(cand.Path, c.subsequence) {
			return false
		}
	}
	return true
}

func hasSubsequence(haystack, needle string) bool {
	j := 0
	for i := 0; i < len(haystack) && j < len(needle); i++ {
		if haystack[i] == needle[j] {
			j++
		}
	}
	return j == len(needle)
}
