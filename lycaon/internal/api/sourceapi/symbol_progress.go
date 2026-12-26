package sourceapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/symbolsearch"
)

const symbolProgressLimit = 16
const symbolProgressTTL = 2 * time.Minute

type symbolProgressCache struct {
	mu      sync.Mutex
	entries map[[32]byte]*symbolProgressEntry
}

type symbolProgressEntry struct {
	retained  bool
	gate      chan struct{}
	users     int
	used      time.Time
	began     symbolRootEpochs
	state     symbolsearch.Progress
	discovery projectsource.DeclarationSearch
}

// begin starts the entry's search over.
func (e *symbolProgressEntry) begin(p *project.Project, leg *search.SymbolPlanLeg, roots []string) {
	e.state = symbolsearch.Progress{}
	e.discovery = declarationSearchIn(leg.DiscoveryScope(), leg.Flags.Include, leg.Flags.Exclude, leg.IncludeDependencies)
	e.began = currentSymbolRootEpochs(p, roots)
}

// finish drops the state of a search that has nothing left to resume.
func (e *symbolProgressEntry) finish() {
	e.state = symbolsearch.Progress{}
	e.discovery = nil
	e.began = nil
}

// symbolRootEpochs is each searched root's change generation when a search began.
type symbolRootEpochs map[string]repochange.Epoch

func currentSymbolRootEpochs(p *project.Project, rootIDs []string) symbolRootEpochs {
	epochs := symbolRootEpochs{}
	for _, root := range p.Roots {
		if len(rootIDs) == 0 || slices.Contains(rootIDs, root.ID) {
			epochs[root.Path] = repochange.CurrentEpoch(root.Path)
		}
	}
	return epochs
}

// moved reports whether a root changed since the search began. Files read
// before the change may have gained a match since.
func (e symbolRootEpochs) moved() bool {
	for path, epoch := range e {
		if !repochange.EpochCurrent(path, epoch) {
			return true
		}
	}
	return false
}

// acquire serializes one query without blocking unrelated queries. Entries hold
// no readers, goroutines, or preparation jobs and expire on bounded LRU use.
func (c *symbolProgressCache) acquire(ctx context.Context, p *project.Project, leg *search.SymbolPlanLeg, roots []string, retain bool) (*symbolProgressEntry, func(), error) {
	if !retain {
		entry := &symbolProgressEntry{}
		entry.begin(p, leg, roots)
		return entry, func() {}, nil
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
	if entry.discovery == nil {
		entry.begin(p, leg, roots)
	}
	return entry, release, nil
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
