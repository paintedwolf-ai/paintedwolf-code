package sourceapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/symbolsearch"
)

const symbolProgressLimit = 16
const symbolProgressTTL = 2 * time.Minute

// symbolRevalidateByteLimit bounds total bytes re-read during one resumed
// slice's freshness check under the normal outline allocation. Retained files
// that cannot be verified within this budget (or within the outline deadline)
// are surgically dropped and re-queued rather than resetting all progress.
const symbolRevalidateByteLimit int64 = 2 << 20

type symbolProgressCache struct {
	mu      sync.Mutex
	entries map[[32]byte]*symbolProgressEntry
}

type symbolProgressEntry struct {
	retained   bool
	gate       chan struct{}
	users      int
	used       time.Time
	generation uint64
	stamp      string
	state      symbolsearch.Progress
	discovery  projectsource.DeclarationSearch
}

func (e *symbolProgressEntry) reset(stamp string, discovery projectsource.DeclarationSearch) {
	e.generation++
	e.state = symbolsearch.Progress{}
	e.discovery = discovery
	e.stamp = stamp
}

// resetIfCompleted clears a retained entry that finished its project slice once
// the enclosing federated leg has no remaining resumable project work. It never
// waits past ctx (the leg budget) and only clears the exact progress generation
// that the settling leg owned, so competing requests never lose newer or reused
// progress on contention.
func (e *symbolProgressEntry) resetIfCompleted(ctx context.Context, generation uint64) {
	if e == nil || generation == 0 || ctx.Err() != nil {
		return
	}
	select {
	case <-e.gate:
	case <-ctx.Done():
		return
	}
	defer func() { e.gate <- struct{}{} }()
	if e.generation == generation && e.state.Complete() {
		e.reset("", nil)
	}
}

func hasResumableDeclarationGap(gaps []projectsource.DeclarationGap) bool {
	for _, gap := range gaps {
		switch gap.Reason {
		case projectsource.DeclarationPending,
			projectsource.DeclarationTimeBudget,
			projectsource.DeclarationCatalogWarming,
			projectsource.DeclarationCatalogIncomplete,
			projectsource.DeclarationCatalogRefreshing,
			projectsource.DeclarationIndexWarming:
			return true
		default:
			continue
		}
	}
	return false
}

// revalidateRetainedMatches re-observes retained match files through the
// root-confined projectsource reader under ctx and byteLimit, enforcing the
// byte budget BEFORE reading at the source owner. Changed files are surgically
// dropped and re-queued; over-budget or timed-out files are classified as
// deferred (dropped without prepending to pending so later candidates are never
// starved) and reported via deferredCount for explicit scoped gap reporting.
func (e *symbolProgressEntry) revalidateRetainedMatches(ctx context.Context, p *project.Project, byteLimit int64) (revalidatedFiles int, rereadBytes int64, deferredCount int) {
	digests := e.state.RetainedFileDigests()
	if len(digests) == 0 {
		return 0, 0, 0
	}
	keys := make([]projectsource.DeclarationFileKey, 0, len(digests))
	for key := range digests {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].RootID != keys[j].RootID {
			return keys[i].RootID < keys[j].RootID
		}
		return keys[i].Path < keys[j].Path
	})
	var changed map[projectsource.DeclarationFileKey]bool
	var deferred map[projectsource.DeclarationFileKey]bool
	markChanged := func(key projectsource.DeclarationFileKey) {
		if changed == nil {
			changed = map[projectsource.DeclarationFileKey]bool{}
		}
		changed[key] = true
	}
	markDeferred := func(key projectsource.DeclarationFileKey) {
		if deferred == nil {
			deferred = map[projectsource.DeclarationFileKey]bool{}
		}
		deferred[key] = true
	}
	for _, key := range keys {
		wantSHA := digests[key]
		if wantSHA == "" {
			markChanged(key)
			continue
		}
		remaining := byteLimit - rereadBytes
		if ctx.Err() != nil || (byteLimit > 0 && remaining <= 0) {
			markDeferred(key)
			continue
		}
		obs, err := projectsource.ObserveProjectSourceBounded(p, projectsource.SourceReadRequest{
			RootID: key.RootID,
			Path:   key.Path,
		}, remaining)
		if err != nil {
			markChanged(key)
			continue
		}
		if obs.OverLimit {
			// File exceeds remaining pre-read validation budget (or max read cap):
			// defer without reading bytes and without starving later candidates.
			markDeferred(key)
			continue
		}
		revalidatedFiles++
		rereadBytes += obs.SizeBytes
		if obs.Revision.SHA256 != wantSHA {
			markChanged(key)
		}
	}
	if len(changed) > 0 {
		e.state.DropAndRequeueFiles(changed)
	}
	if len(deferred) > 0 {
		e.state.DropDeferredFiles(deferred)
	}
	return revalidatedFiles, rereadBytes, len(deferred)
}

type symbolSourceStamp struct {
	Root        string
	Revision    uint64
	Instance    uint64
	Epoch       repochange.Epoch
	Continuity  uint64
	Watched     bool
	ValidatedAt time.Time
}

func symbolStamp(ctx context.Context, p *project.Project, rootIDs []string) (string, error) {
	var stamps []symbolSourceStamp
	for _, root := range p.Roots {
		selected := len(rootIDs) == 0
		for _, id := range rootIDs {
			selected = selected || id == root.ID
		}
		if !selected {
			continue
		}
		observed := time.Now()
		status, err := sourcecatalog.Process().Trees.IndexStatus(ctx, p.ID, sourcecatalog.Root{ID: root.ID, Path: root.Path})
		if err != nil {
			return "", err
		}
		// A root with no published generation has nothing older for this slice to
		// read, so the generation it goes on to read cannot predate this sample.
		validated := status.ValidatedAt
		if validated.IsZero() {
			validated = observed
		}
		watch := repochange.Coverage(root.Path)
		stamps = append(stamps, symbolSourceStamp{
			Root: root.Path, Revision: status.Revision, Instance: status.Instance,
			Epoch: repochange.CurrentEpoch(root.Path), ValidatedAt: validated,
			Continuity: watch.Continuity(), Watched: watch.Complete,
		})
	}
	body, err := json.Marshal(stamps)
	return string(body), err
}

// acquire serializes one query without blocking unrelated queries. Entries hold
// no readers, goroutines, or preparation jobs and expire on bounded LRU use.
func (c *symbolProgressCache) acquire(ctx context.Context, p *project.Project, leg *search.SymbolPlanLeg, roots []string, retain bool) (*symbolProgressEntry, func(), error) {
	if !retain {
		return unretainedSymbolProgress(ctx, p, leg, roots)
	}
	body, err := json.Marshal(struct {
		Project             string
		Attached            []project.Root
		Name                string
		Query               any
		Roots               []string
		Flags               search.MatchFlags
		Excludes            []string
		IncludeDependencies bool
	}{p.ID, p.Roots, leg.Name, symbolQueryIdentity(leg.Query), roots, leg.Flags, leg.ExcludeDirs, leg.IncludeDependencies})
	if err != nil {
		return nil, nil, err
	}
	key := sha256.Sum256(body)
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[[32]byte]*symbolProgressEntry{}
	}
	now := time.Now()
	var oldest [32]byte
	found := false
	for k, item := range c.entries {
		if item.users > 0 {
			continue
		}
		if now.Sub(item.used) >= symbolProgressTTL {
			delete(c.entries, k)
			continue
		}
		if !found || item.used.Before(c.entries[oldest].used) {
			oldest, found = k, true
		}
	}
	entry := c.entries[key]
	if entry == nil {
		if len(c.entries) >= symbolProgressLimit && found {
			delete(c.entries, oldest)
		}
		entry = &symbolProgressEntry{gate: make(chan struct{}, 1), used: now}
		entry.gate <- struct{}{}
		if len(c.entries) < symbolProgressLimit {
			c.entries[key] = entry
			entry.retained = true
		}
	}
	entry.used = now
	entry.users++
	c.mu.Unlock()
	withdraw := func() {
		c.mu.Lock()
		entry.users--
		entry.used = time.Now()
		c.mu.Unlock()
	}
	select {
	case <-entry.gate:
	case <-ctx.Done():
		withdraw()
		return nil, nil, ctx.Err()
	}
	release := func() { entry.gate <- struct{}{}; withdraw() }
	stamp, err := symbolStamp(ctx, p, roots)
	if err != nil {
		release()
		return nil, nil, err
	}
	if entry.discovery == nil || entry.stamp != stamp || !symbolEpochsCurrent(entry.stamp) {
		entry.reset(stamp, declarationSearchIn(leg.DiscoveryScope(), leg.Flags.Include, leg.Flags.Exclude, leg.IncludeDependencies))
	}
	return entry, release, nil
}

func symbolEpochsCurrent(stamp string) bool {
	var sources []symbolSourceStamp
	if json.Unmarshal([]byte(stamp), &sources) != nil {
		return false
	}
	for _, source := range sources {
		watch := repochange.Coverage(source.Root)
		if !repochange.EpochCurrent(source.Root, source.Epoch) || source.Continuity != watch.Continuity() ||
			source.Watched != watch.Complete || (source.Watched && source.Continuity == 0) {
			return false
		}
		// Incomplete watches trust an observed generation only within the catalog
		// reconciliation interval; discovery coverage gaps remain independent.
		if !watch.Complete &&
			(source.ValidatedAt.IsZero() || time.Since(source.ValidatedAt) > repochange.CoverageRevalidationInterval) {
			return false
		}
	}
	return true
}

// Tag every AST node: AND and OR deliberately have the same Go field shape.
func symbolQueryIdentity(node search.Node) any {
	switch n := node.(type) {
	case search.AndExpr:
		children := make([]any, 1, len(n.Exprs)+1)
		children[0] = "and"
		for _, child := range n.Exprs {
			children = append(children, symbolQueryIdentity(child))
		}
		return children
	case search.OrExpr:
		children := make([]any, 1, len(n.Exprs)+1)
		children[0] = "or"
		for _, child := range n.Exprs {
			children = append(children, symbolQueryIdentity(child))
		}
		return children
	case search.NotExpr:
		return []any{"not", symbolQueryIdentity(n.Expr)}
	case search.FilterExpr:
		return []any{"filter", n.Field, n.Value}
	case search.TextExpr:
		return []any{"text", n.Text, n.Phrase}
	case nil:
		return nil
	default:
		return fmt.Sprintf("%#v", node)
	}
}

// A stable federated leg reserves progress for its first bounded project set.
// Overflow can still finish in the foreground; unfinished work is a terminal
// retention bound because another request would restart the same slice.
func symbolProgressGap(retained bool) projectsource.DeclarationGap {
	if retained {
		return projectsource.DeclarationGap{Reason: projectsource.DeclarationPending}
	}
	return projectsource.DeclarationGap{Reason: projectsource.DeclarationSymbolBudget, Limit: symbolProgressLimit}
}

func unretainedSymbolProgress(ctx context.Context, p *project.Project, leg *search.SymbolPlanLeg, roots []string) (*symbolProgressEntry, func(), error) {
	stamp, err := symbolStamp(ctx, p, roots)
	if err != nil {
		return nil, nil, err
	}
	entry := &symbolProgressEntry{
		stamp:     stamp,
		discovery: declarationSearchIn(leg.DiscoveryScope(), leg.Flags.Include, leg.Flags.Exclude, leg.IncludeDependencies),
	}
	return entry, func() {}, nil
}
