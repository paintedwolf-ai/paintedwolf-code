package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/workcount"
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
	Scope                    FileScope
	SubtreePrefix            string
	MinDepth                 int
	MaxDepth                 int
	HasMaxDepth              bool
	Kinds                    []EntryKind
	BasenameExact            string
	BasenamePrefix           string
	BasenameCaseSensitive    bool
	RequiredLiterals         []string
	LiteralsCaseSensitive    bool
	Subsequence              string
	SubsequenceCaseSensitive bool
	FollowSymlinks           bool
	Unrepresentable          bool
	PageSize                 int
}

// PathCandidateStats tracks measured query work separately from catalog pass counters.
type PathCandidateStats struct {
	QueryRowsExamined int64
	QueryRowsProbed   int64
	QueryRowsReturned int64
	FrontierScopes    int64
	FrontierVisits    int64
	PeakBuffered      int
}

var (
	catalogQueryRowsExamined = workcount.For("catalog_query_rows_examined")
	catalogQueryRowsProbed   = workcount.For("catalog_query_rows_probed")
	catalogQueryRowsReturned = workcount.For("catalog_query_rows_returned")
	catalogFrontierVisits    = workcount.For("catalog_frontier_visits")
)

const candidateColumns = "path,parent,name,depth,is_dir,symlink,regular,hidden,agent_metadata,size,mode,modified,refused,first_listed"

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
		if q.BasenameCaseSensitive {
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
		if q.BasenameCaseSensitive {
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

func selectiveProbeWindow(pageSize int) int {
	return min(TreeFilePageLimit, max(pageSize*4, 64))
}

// PathCandidateIterator pages authorized path candidates from a pinned catalog
// generation in component-wise traversal order alongside disjoint live frontiers.
type PathCandidateIterator struct {
	reader        *IndexReader
	ownsReader    bool
	root          Root
	status        TreeStatus
	proof         ScopeCoverageProof
	frontier      []LiveFrontierScope
	invalidDirs   map[string]struct{}
	validParents  map[string]bool
	compiled      compiledCandidateQuery
	stats         PathCandidateStats
	dirBaselines  map[string]os.FileInfo
	afterReadHook func()
	lastEmitted   string
	invalidated   bool

	// DFS state for streaming scans over node_children(parent, path).
	dfsInit  bool
	dfsStack []dfsFrame

	// Bounded selective probe state: holds at most selectiveProbeWindow(pageSize)
	// items for sparse queries; broad queries fall back immediately to DFS.
	selProbed      bool
	selFallbackDFS bool
	selItems       []PathCandidate
	selPos         int

	done bool
}

type dfsFrame struct {
	dir     string
	mode    uint32
	after   string
	batch   []PathCandidate
	idx     int
	fetched bool
	eof     bool
}

// OpenPathCandidates opens a paged path-candidate iterator bound to projectID
// and root. When no readable generation exists yet (warming, failed, or
// detached), it returns a frontier-only iterator so callers fall back cleanly
// to live traversal for the affected scope.
func (c *TreeStores) OpenPathCandidates(ctx context.Context, projectID string, root Root, wait time.Duration, query PathCandidateQuery) (*PathCandidateIterator, TreeStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, TreeStatus{}, err
	}
	compiled := compilePathCandidateQuery(query)
	reader, status, err := c.OpenIndex(ctx, projectID, root, wait)
	if err != nil {
		if errors.Is(err, pagedview.ErrExpired) {
			it := frontierOnlyIterator(projectID, root, status, compiled, FrontierDetached, "root store retired or detached", true)
			return it, status, nil
		}
		return nil, status, err
	}
	if reader == nil {
		reason := FrontierIncompleteGeneration
		detail := status.Error
		if detail == "" {
			detail = string(status.State)
		}
		it := frontierOnlyIterator(projectID, root, status, compiled, reason, detail, false)
		return it, status, nil
	}
	it, err := reader.openPathCandidates(ctx, query, compiled, true)
	if err != nil {
		_ = reader.Close()
		return nil, status, err
	}
	return it, status, nil
}

// OpenPathCandidates opens a paged path-candidate iterator over this reader's
// already-pinned generation. Closing the iterator does not close the reader.
func (r *IndexReader) OpenPathCandidates(ctx context.Context, query PathCandidateQuery) (*PathCandidateIterator, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errors.New("nil catalog index reader")
	}
	return r.openPathCandidates(ctx, query, compilePathCandidateQuery(query), false)
}

func (r *IndexReader) openPathCandidates(ctx context.Context, query PathCandidateQuery, compiled compiledCandidateQuery, ownsReader bool) (*PathCandidateIterator, error) {
	proof, frontier, invalidDirs, examined, err := r.evaluateScopeCoverage(ctx, compiled.subtree, compiled.provenExclusion, query.FollowSymlinks, query.Unrepresentable)
	if err != nil {
		return nil, err
	}
	it := &PathCandidateIterator{
		reader:      r,
		ownsReader:  ownsReader,
		root:        r.store.root,
		status:      r.Status,
		proof:       proof,
		frontier:    frontier,
		invalidDirs: invalidDirs,
		compiled:    compiled,
		stats: PathCandidateStats{
			FrontierScopes: int64(len(frontier)),
		},
	}
	it.recordExamined(examined)
	return it, nil
}

func frontierOnlyIterator(projectID string, root Root, status TreeStatus, compiled compiledCandidateQuery, reason FrontierReason, detail string, retired bool) *PathCandidateIterator {
	frontier := []LiveFrontierScope{{Path: compiled.subtree, Reason: reason, Detail: detail}}
	proof := ScopeCoverageProof{
		ProjectID:       projectID,
		RootID:          root.ID,
		RootPath:        root.Path,
		Subtree:         compiled.subtree,
		Instance:        status.Instance,
		Revision:        status.Revision,
		Complete:        status.Complete,
		Refreshing:      status.Refreshing,
		Retired:         retired,
		ProvenExclusion: compiled.provenExclusion,
		FrontierCount:   len(frontier),
	}
	return &PathCandidateIterator{
		root:     root,
		status:   status,
		proof:    proof,
		frontier: frontier,
		compiled: compiled,
		stats:    PathCandidateStats{FrontierScopes: int64(len(frontier))},
		done:     true,
	}
}

func (it *PathCandidateIterator) Status() TreeStatus            { return it.status }
func (it *PathCandidateIterator) Root() Root                    { return it.root }
func (it *PathCandidateIterator) Proof() ScopeCoverageProof     { return it.proof }
func (it *PathCandidateIterator) Stats() PathCandidateStats     { return it.stats }
func (it *PathCandidateIterator) LastEmittedPath() string       { return it.lastEmitted }
func (it *PathCandidateIterator) Invalidated() bool             { return it.invalidated }
func (it *PathCandidateIterator) Frontier() []LiveFrontierScope { return slices.Clone(it.frontier) }

// SubtreeEntryCount returns the total count of indexed descendant entries under
// the queried subtree (respecting MaxDepth when set) and whether the root
// generation is measured (complete with no bounded/refused directories).
func (it *PathCandidateIterator) SubtreeEntryCount(ctx context.Context) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if it == nil || it.reader == nil || it.proof.Retired || !it.proof.AncestorsValid {
		return 0, false, nil
	}
	if it.status.State != StateReady || !it.status.Complete || it.status.Refreshing || it.status.Error != "" {
		return 0, false, nil
	}
	cov, err := it.reader.Coverage(ctx)
	if err != nil {
		return 0, false, err
	}
	if !cov.DiscoveryComplete || cov.Refreshing || cov.Error != "" || cov.BoundedDirectories > 0 {
		return 0, false, nil
	}
	clauses := []string{"indexed=1", "path<>?"}
	args := []any{it.compiled.subtree}
	if it.compiled.subtree != "." {
		clauses = append(clauses, "path>=? AND path<?")
		args = append(args, it.compiled.subtree+"/", it.compiled.subtree+"0")
	}
	if it.compiled.hasMaxDepth {
		clauses = append(clauses, "depth<=?")
		args = append(args, it.compiled.maxDepth)
	}
	var count int64
	// #nosec G202 -- clauses are internal fixed templates; all values are bound.
	err = it.reader.tx.QueryRowContext(ctx, "SELECT count(*) FROM nodes WHERE "+strings.Join(clauses, " AND "), args...).Scan(&count)
	it.recordExamined(1)
	if err != nil {
		return 0, false, err
	}
	return count, true, nil
}

// RootEntryCount returns the total count of indexed descendant entries across
// the entire root generation and whether the root is measured.
func (it *PathCandidateIterator) RootEntryCount(ctx context.Context) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if it == nil || it.reader == nil || it.proof.Retired || !it.proof.AncestorsValid {
		return 0, false, nil
	}
	if it.status.State != StateReady || !it.status.Complete || it.status.Refreshing || it.status.Error != "" {
		return 0, false, nil
	}
	cov, err := it.reader.Coverage(ctx)
	if err != nil {
		return 0, false, err
	}
	if !cov.DiscoveryComplete || cov.Refreshing || cov.Error != "" || cov.BoundedDirectories > 0 {
		return 0, false, nil
	}
	var count int64
	err = it.reader.tx.QueryRowContext(ctx, "SELECT count(*) FROM nodes WHERE indexed=1 AND path<>'.'").Scan(&count)
	it.recordExamined(1)
	if err != nil {
		return 0, false, err
	}
	return count, true, nil
}

// RecordFrontierVisit records live traversal visits against the iterator and
// root telemetry counters without affecting catalog pass counters.
func (it *PathCandidateIterator) RecordFrontierVisit(n int64) {
	if it == nil || n <= 0 {
		return
	}
	it.stats.FrontierVisits += n
	if it.reader != nil && it.reader.store != nil {
		it.reader.store.work.frontierVisits.Add(n)
		catalogFrontierVisits.Add(it.reader.store.root.ID, n)
	} else if it.root.ID != "" {
		catalogFrontierVisits.Add(it.root.ID, n)
	}
}

// VisitFrontier invokes visit for each disjoint live frontier scope in
// traversal order, recording frontier visit telemetry.
func (it *PathCandidateIterator) VisitFrontier(ctx context.Context, visit func(LiveFrontierScope) error) error {
	if it == nil {
		return nil
	}
	for _, scope := range it.frontier {
		if err := ctx.Err(); err != nil {
			return err
		}
		it.RecordFrontierVisit(1)
		if err := visit(scope); err != nil {
			return err
		}
	}
	return nil
}

// Close releases the iterator and its owned IndexReader (if any).
func (it *PathCandidateIterator) Close() error {
	if it == nil {
		return nil
	}
	it.done = true
	if it.ownsReader && it.reader != nil {
		r := it.reader
		it.reader = nil
		return r.Close()
	}
	return nil
}

func (it *PathCandidateIterator) recordExamined(n int64) {
	if n <= 0 {
		return
	}
	it.stats.QueryRowsExamined += n
	if it.reader != nil {
		it.reader.RowsRead += int(n)
		if it.reader.store != nil {
			it.reader.store.work.rowsRead.Add(n)
			it.reader.store.work.queryRowsExamined.Add(n)
			catalogQueryRowsExamined.Add(it.reader.store.root.ID, n)
		}
	}
}

func (it *PathCandidateIterator) recordProbed(n int64) {
	if n <= 0 {
		return
	}
	it.stats.QueryRowsProbed += n
	if it.reader != nil && it.reader.store != nil {
		it.reader.store.work.queryRowsProbed.Add(n)
		catalogQueryRowsProbed.Add(it.reader.store.root.ID, n)
	}
}

func (it *PathCandidateIterator) recordReturned(n int64) {
	if n <= 0 {
		return
	}
	it.stats.QueryRowsReturned += n
	if it.reader != nil && it.reader.store != nil {
		it.reader.store.work.queryRowsReturned.Add(n)
		catalogQueryRowsReturned.Add(it.reader.store.root.ID, n)
	}
}

func (it *PathCandidateIterator) recordBuffered(n int) {
	if n > it.stats.PeakBuffered {
		it.stats.PeakBuffered = n
	}
}

// NextPage returns the next page of PathCandidates in component-wise traversal
// order, bounded by PageSize (at most TreeFilePageLimit). It revalidates
// coverage on every page and returns ErrCoverageInvalidated if the generation,
// invalidation epoch, watcher coverage, directory access, or root attachment
// changed mid-iteration. Returns (nil, nil) when exhausted.
func (it *PathCandidateIterator) NextPage(ctx context.Context) ([]PathCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if it == nil || it.done || it.reader == nil {
		return nil, nil
	}
	if it.inFrontier(it.compiled.subtree) {
		it.done = true
		return nil, nil
	}
	if err := it.revalidateForDelivery(ctx, nil); err != nil {
		return nil, err
	}
	var page []PathCandidate
	var err error
	if it.compiled.selective && !it.selFallbackDFS {
		page, err = it.nextSelectivePage(ctx)
	} else {
		page, err = it.nextDFSPage(ctx)
	}
	if err != nil {
		return nil, err
	}
	if it.afterReadHook != nil {
		it.afterReadHook()
	}
	// Revalidate coverage and every ancestor chain in page right before delivery
	// (including zero-hit / EOF pages) so mid-probe mutations never leak stale rows
	// or silent stale negatives.
	if err := it.revalidateForDelivery(ctx, page); err != nil {
		return nil, err
	}
	if len(page) > 0 {
		it.lastEmitted = page[len(page)-1].Path
		it.recordReturned(int64(len(page)))
	}
	return page, nil
}

func (it *PathCandidateIterator) nextSelectivePage(ctx context.Context) ([]PathCandidate, error) {
	if !it.selProbed {
		it.selProbed = true
		fellBack, err := it.probeSelectiveCandidates(ctx)
		if err != nil {
			return nil, err
		}
		if fellBack {
			it.selFallbackDFS = true
			return it.nextDFSPage(ctx)
		}
	}
	if it.selPos >= len(it.selItems) {
		it.done = true
		return nil, nil
	}
	end := min(it.selPos+it.compiled.pageSize, len(it.selItems))
	page := slices.Clone(it.selItems[it.selPos:end])
	it.selPos = end
	if it.selPos >= len(it.selItems) {
		it.done = true
	}
	return page, nil
}

// probeSelectiveCandidates performs one bounded SQLite probe up to window+1
// rows. Sparse selective queries fit within the window and sort in traversal
// order; broad queries discard the buffer immediately and fall back to bounded
// streaming DFS.
func (it *PathCandidateIterator) probeSelectiveCandidates(ctx context.Context) (bool, error) {
	window := selectiveProbeWindow(it.compiled.pageSize)
	clauses := []string{"indexed=1"}
	var args []any
	if it.compiled.scope.Audience != HumanAudience {
		clauses = append(clauses, "agent_metadata=0")
	}
	if !it.compiled.scope.IncludeHidden {
		clauses = append(clauses, "(hidden=0 OR path='.')")
	}
	if it.compiled.subtree != "." {
		clauses = append(clauses, "(path=? OR (path>=? AND path<?))")
		args = append(args, it.compiled.subtree, it.compiled.subtree+"/", it.compiled.subtree+"0")
	}
	if it.compiled.minDepth > 0 {
		clauses = append(clauses, "depth>=?")
		args = append(args, it.compiled.minDepth)
	}
	if it.compiled.hasMaxDepth {
		clauses = append(clauses, "depth<=?")
		args = append(args, it.compiled.maxDepth)
	}
	if it.compiled.kindClause != "" {
		clauses = append(clauses, it.compiled.kindClause)
	}
	clauses = append(clauses, it.compiled.predicateClauses...)
	args = append(args, it.compiled.predicateArgs...)
	args = append(args, window+1)

	// #nosec G202 -- clauses are internal fixed templates; all values are bound.
	rows, err := it.reader.tx.QueryContext(ctx,
		"SELECT "+candidateColumns+" FROM nodes WHERE "+strings.Join(clauses, " AND ")+" ORDER BY path LIMIT ?",
		args...)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	scanned, _, rawCount, err := it.scanCandidateRowsCounted(ctx, rows, true)
	if err != nil {
		return false, err
	}
	if rawCount > window {
		// Broad selective result: discard probe buffer and stream via bounded DFS.
		return true, nil
	}
	slices.SortFunc(scanned, func(a, b PathCandidate) int {
		return CompareTraversalOrder(a.Path, b.Path)
	})
	it.selItems = scanned
	it.recordBuffered(len(scanned))
	return false, nil
}

func (it *PathCandidateIterator) nextDFSPage(ctx context.Context) ([]PathCandidate, error) {
	page := make([]PathCandidate, 0, it.compiled.pageSize)
	if !it.dfsInit {
		it.dfsInit = true
		rootCand, found, err := it.readSingleNode(ctx, it.compiled.subtree)
		if err != nil {
			return nil, err
		}
		if !found || it.inFrontier(rootCand.Path) {
			it.done = true
			return nil, nil
		}
		if it.compiled.matchesCandidate(rootCand) {
			page = append(page, rootCand)
		}
		if it.shouldDescend(rootCand) {
			it.dfsStack = append(it.dfsStack, dfsFrame{dir: rootCand.Path, mode: rootCand.Mode})
		}
	}
	for len(page) < it.compiled.pageSize && len(it.dfsStack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		frame := &it.dfsStack[len(it.dfsStack)-1]
		if !frame.fetched || frame.idx >= len(frame.batch) {
			if frame.eof {
				it.dfsStack = it.dfsStack[:len(it.dfsStack)-1]
				continue
			}
			batch, lastPath, eof, err := it.readChildrenBatch(ctx, frame.dir, frame.after)
			if err != nil {
				return nil, err
			}
			frame.batch = batch
			frame.idx = 0
			frame.fetched = true
			frame.eof = eof
			if lastPath != "" {
				frame.after = lastPath
			}
			it.recordBuffered(it.currentDFSBuffered())
			if len(batch) == 0 {
				if eof {
					it.dfsStack = it.dfsStack[:len(it.dfsStack)-1]
				}
				continue
			}
		}
		child := frame.batch[frame.idx]
		frame.idx++
		if it.inFrontier(child.Path) {
			continue
		}
		if it.compiled.matchesCandidate(child) {
			page = append(page, child)
		}
		if it.shouldDescend(child) {
			it.dfsStack = append(it.dfsStack, dfsFrame{dir: child.Path, mode: child.Mode})
		}
	}
	if len(page) == 0 {
		it.done = true
		return nil, nil
	}
	return page, nil
}

func (it *PathCandidateIterator) currentDFSBuffered() int {
	total := 0
	for _, f := range it.dfsStack {
		if f.idx < len(f.batch) {
			total += len(f.batch) - f.idx
		}
	}
	return total
}

func (it *PathCandidateIterator) shouldDescend(c PathCandidate) bool {
	if c.Kind != EntryKindDir {
		return false
	}
	if it.inFrontier(c.Path) {
		return false
	}
	if it.compiled.hasMaxDepth && c.Depth >= it.compiled.maxDepth {
		return false
	}
	if it.compiled.scope.Audience != HumanAudience && c.AgentMetadata {
		return false
	}
	if !it.compiled.scope.IncludeHidden && c.Hidden {
		return false
	}
	return true
}

func (it *PathCandidateIterator) readSingleNode(ctx context.Context, rel string) (PathCandidate, bool, error) {
	rows, err := it.reader.tx.QueryContext(ctx,
		"SELECT "+candidateColumns+" FROM nodes WHERE path=? AND indexed=1 LIMIT 1", rel)
	if err != nil {
		return PathCandidate{}, false, err
	}
	defer func() { _ = rows.Close() }()
	scanned, _, _, err := it.scanCandidateRowsCounted(ctx, rows, false)
	if err != nil || len(scanned) == 0 {
		return PathCandidate{}, false, err
	}
	return scanned[0], true, nil
}

func (it *PathCandidateIterator) readChildrenBatch(ctx context.Context, parent, after string) ([]PathCandidate, string, bool, error) {
	rows, err := it.reader.tx.QueryContext(ctx,
		"SELECT "+candidateColumns+" FROM nodes INDEXED BY node_children WHERE parent=? AND path>? AND indexed=1 ORDER BY path LIMIT ?",
		parent, after, it.compiled.pageSize)
	if err != nil {
		return nil, "", true, err
	}
	defer func() { _ = rows.Close() }()
	scanned, lastPath, rawCount, err := it.scanCandidateRowsCounted(ctx, rows, false)
	if err != nil {
		return nil, "", true, err
	}
	return scanned, lastPath, rawCount < it.compiled.pageSize, nil
}

func (it *PathCandidateIterator) scanCandidateRowsCounted(ctx context.Context, rows *sql.Rows, applyFilter bool) ([]PathCandidate, string, int, error) {
	var out []PathCandidate
	var lastPath string
	var examined int64
	for rows.Next() {
		var c PathCandidate
		var isDir, isSymlink, regular, hidden, agentMeta bool
		var modified, firstListed int64
		if err := rows.Scan(
			&c.Path, &c.Parent, &c.Name, &c.Depth,
			&isDir, &isSymlink, &regular, &hidden, &agentMeta,
			&c.Size, &c.Mode, &modified, &c.Refused, &firstListed,
		); err != nil {
			it.recordExamined(examined)
			return nil, "", int(examined), err
		}
		examined++
		lastPath = c.Path
		if it.inFrontier(c.Path) {
			continue
		}
		c.RootID = it.root.ID
		if c.Path == "." {
			hidden = false
			agentMeta = false
		}
		c.Hidden = hidden
		c.AgentMetadata = agentMeta
		c.Modified = time.Unix(0, modified).UTC()
		c.TargetIsDir = isSymlink && isDir

		var parentObserved bool
		if c.Path == "." {
			parentObserved = it.proof.AncestorsValid && it.parentObservationValid(ctx, ".")
		} else {
			parentObserved = firstListed > 0 && it.parentObservationValid(ctx, c.Parent)
		}
		c.Kind = DeriveEntryKind(regular, isDir, isSymlink, c.Mode, parentObserved)
		if !applyFilter || it.compiled.matchesCandidate(c) {
			out = append(out, c)
		}
	}
	it.recordExamined(examined)
	it.recordProbed(examined)
	return out, lastPath, int(examined), rows.Err()
}

// TierPathCandidatesPage serves ranked regular-file UI tiers (used by
// projectsource Crossbar search) through the shared pinned IndexReader while
// recording query telemetry independently from catalog pass counters.
func (r *IndexReader) TierPathCandidatesPage(ctx context.Context, scope FileScope, query string, match FilePathMatch, after string, limit int) ([]string, error) {
	paths, err := r.MatchingFilePathsPage(ctx, scope, query, match, after, limit)
	if n := int64(len(paths)); n > 0 && r != nil && r.store != nil {
		r.store.work.queryRowsExamined.Add(n)
		r.store.work.queryRowsProbed.Add(n)
		r.store.work.queryRowsReturned.Add(n)
		catalogQueryRowsExamined.Add(r.store.root.ID, n)
		catalogQueryRowsProbed.Add(r.store.root.ID, n)
		catalogQueryRowsReturned.Add(r.store.root.ID, n)
	}
	return paths, err
}
