package sourcecatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/workscope"
)

// Root and scoped generations have independent retention limits.
const (
	defaultRootRecordLimit   = 8
	defaultScopedRecordLimit = 24
	// defaultByteBudget bounds retained entry text across both pools.
	defaultByteBudget    = 192 << 20
	maxRootBuildAttempts = 4
)

// detachedRefreshMaxWait bounds speculative refresh admission.
const detachedRefreshMaxWait = 30 * time.Second

// ErrRefreshUnresolved reports that bounded catalog refresh attempts ended
// without settling a current generation.
var ErrRefreshUnresolved = errors.New("source catalog refresh unresolved")

type buildAttempt struct {
	done          chan struct{}
	unresolvedErr error
}

type record struct {
	projectID string
	signature string
	roots     []Root
	scoped    bool
	snapshot  Snapshot
	// bytes is the retained size of the published generation, zero while cold.
	bytes               int64
	stale               bool
	mustAdvanceRevision bool
	building            bool
	attempt             *buildAttempt
	cancel              context.CancelFunc
	lastUsed            time.Time
	// validatedAt is the last successful filesystem walk. It bounds reuse when
	// watcher coverage is incomplete and epoch equality cannot prove freshness.
	validatedAt time.Time
	// observed is the newest epoch whose change this catalog has classified;
	// what the change touched is recorded in dirtyPaths or fullReconcile.
	observed      repochange.Epoch
	dirtyPaths    map[string]struct{}
	fullReconcile bool
}

// settle ends the record's build. The build context carries its caller's
// values, such as an HTTP request and the host serving it; the record outlives both.
func (r *record) settle(unresolvedErr error) {
	r.building = false
	r.cancel()
	r.cancel = nil
	r.attempt.unresolvedErr = unresolvedErr
	close(r.attempt.done)
}

// ScopeProvider supplies walk budgets and traversal order without excluding paths.
type ScopeProvider interface {
	Catalog(ctx context.Context, root string) *sourcescope.Scope
}

// Catalog coalesces source scans and atomically publishes immutable snapshots.
type Catalog struct {
	Directories *Directories
	Trees       *TreeStores
	mu          sync.Mutex
	records     map[string]*record
	revision    uint64
	// rootLimit and scopedLimit bound each pool's record count.
	rootLimit   int
	scopedLimit int
	byteBudget  int64
	now         func() time.Time
	build       func(context.Context, []Root, walkPolicy) (Snapshot, error)
	onJoinWait  func()
	Literals    *LiteralSearch
}

type scopeRegistration struct {
	provider ScopeProvider
	work     workscope.Group
}

func (r *scopeRegistration) Catalog(ctx context.Context, root string) *sourcescope.Scope {
	workCtx, finish, err := r.work.Begin(ctx)
	if err != nil {
		return nil
	}
	defer finish()
	return r.provider.Catalog(workCtx, root)
}

// SetScopes installs traversal policy and returns its owner's drain.
func (c *Catalog) SetScopes(scopes ScopeProvider) func(context.Context) error {
	if c == nil || scopes == nil {
		return func(context.Context) error { return nil }
	}
	registration := &scopeRegistration{provider: scopes}
	c.Trees.scopesMu.Lock()
	c.Trees.scopes = registration
	c.Trees.scopesMu.Unlock()
	return func(ctx context.Context) error {
		c.Trees.scopesMu.Lock()
		if c.Trees.scopes == registration {
			c.Trees.scopes = nil
		}
		c.Trees.scopesMu.Unlock()
		registration.work.Stop()
		if err := registration.work.Wait(ctx); err != nil {
			return err
		}
		c.Trees.scopesMu.Lock()
		registration.provider = nil
		c.Trees.scopesMu.Unlock()
		return nil
	}
}

func New() *Catalog {
	catalog := &Catalog{
		records:     make(map[string]*record),
		rootLimit:   defaultRootRecordLimit,
		scopedLimit: defaultScopedRecordLimit,
		byteBudget:  defaultByteBudget,
		now:         time.Now, build: buildSnapshot,
		Literals: &LiteralSearch{cache: newLiteralIndexCache(), broker: backgroundwork.Process()},
	}
	catalog.Trees = &TreeStores{broker: backgroundwork.Process(), limit: defaultRootRecordLimit + defaultScopedRecordLimit}
	catalog.Directories = &Directories{trees: catalog.Trees}
	catalog.Trees.Directories = catalog.Directories
	return catalog
}

var (
	processOnce sync.Once
	process     *Catalog
)

// Process returns the source catalog shared by HTTP and native tools.
func Process() *Catalog {
	processOnce.Do(func() {
		process = New()
		process.Trees.watch = repochange.EnsureAttachedRoot
		repochange.RegisterObserver(process.observeRepoChange)
	})
	return process
}

// observeRepoChange applies one repository change to the catalog's generations.
func (c *Catalog) observeRepoChange(_ context.Context, event repochange.Event) {
	switch event.Kind {
	case repochange.WorktreeChanged:
		c.InvalidateRootChange(event.ProjectDir, event.Paths, repochange.StructuralPaths(event)) //nolint:contextcheck // Catalog refresh outlives event delivery.
	case repochange.HeadMoved:
		if !repochange.Coverage(event.ProjectDir).Complete {
			c.InvalidateRoot(event.ProjectDir) //nolint:contextcheck // Catalog refresh outlives event delivery.
			return
		}
		// Complete watcher coverage supplies the worktree events for a ref move.
		c.observeEpoch(event.ProjectDir)
	case repochange.IndexChanged:
		// An index write leaves the tree as it was.
		c.observeEpoch(event.ProjectDir)
	}
}

// OpenDependencyIndex builds a fresh request-owned index without expanding the eager catalog.
// Closing its reader joins its preparation and removes the private index files.
func (c *TreeStores) OpenDependencyIndex(ctx context.Context, projectID string, root Root, selectedPaths ...string) (*IndexReader, error) {
	for _, selected := range selectedPaths {
		clean := filepath.ToSlash(filepath.Clean(selected))
		if filepath.IsAbs(selected) || clean != selected || clean == "." || clean == ".." || hasParentPrefix(clean) {
			return nil, os.ErrPermission
		}
	}
	dir, err := os.MkdirTemp("", "paintedwolf-dependency-search-*")
	if err != nil {
		return nil, err
	}
	temporary := New()
	temporary.Trees.treeDir = dir
	temporary.Trees.broker = c.broker
	var once sync.Once
	var cleanupErr error
	cleanup := func() error {
		once.Do(func() { cleanupErr = errors.Join(temporary.Drain(context.WithoutCancel(ctx)), os.RemoveAll(dir)) })
		return cleanupErr
	}
	store, err := temporary.Trees.indexStore(ctx, projectID, root)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	store.policy = c.policyFor(ctx, root.Path)
	store.policy.includeDependencies = true
	store.policy.selectedPaths = append([]string(nil), selectedPaths...)
	if err = store.reconcile(ctx, repochange.CurrentEpoch(root.Path)); err != nil {
		_ = cleanup()
		return nil, err
	}
	database, transaction, status, err := store.readTx(ctx, store.status)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	return &IndexReader{db: database, tx: transaction, Status: status, store: store, cleanup: cleanup}, nil
}

// BoundaryPath identifies lazy indexing policy without changing read admission.
func (c *Catalog) BoundaryPath(ctx context.Context, root, rel string, isDir bool) string {
	return c.Trees.policyFor(ctx, root).boundaryPath(rel, isDir)
}

// ObserveDependencyScope walks an explicitly named lazy subtree afresh without retaining it.
func (c *Catalog) ObserveDependencyScope(ctx context.Context, root Root) (Snapshot, error) {
	roots, err := cleanRoots([]Root{root})
	if err != nil {
		return Snapshot{}, err
	}
	root = roots[0]
	within := root.Path
	if root.Within != "" {
		within = root.Within
	}
	base, err := filepath.Rel(within, root.Path)
	if err != nil || base == ".." || hasParentPrefix(base) {
		return Snapshot{}, os.ErrPermission
	}
	policy := c.Trees.policyFor(ctx, within).under(filepath.ToSlash(base))
	policy.includeDependencies = true
	return buildSnapshot(ctx, roots, policy)
}

const declarationStoreDirName = "declarations-v1"

// FileRevisionKey returns the canonical revision key (size:mtime:ctime:mode:dev:ino)
// for a live os.FileInfo so callers can verify cached declaration freshness.
func FileRevisionKey(info os.FileInfo) string {
	return declindex.FormatRevisionKey(info, fileStampOf(info))
}

// DeclarationQuery selects declarations from a root's declaration inventory.
type DeclarationQuery struct {
	ProjectID        string
	Root             Root
	Scope            FileScope
	SubtreePrefix    string
	Name             string
	Prefix           string
	Subseq           string
	FoldCase         bool
	Drafts           declindex.DeclarationDraftOverlay
	Extractor        declindex.DeclarationExtractor
	Admits           func(relPath string) bool
	AdmitsDir        func(relPath string) bool
	AdmitsCacheKey   string
	MaxFilesPerBatch int
	MaxFileBytes     int64
	WarmOnly         bool
	Limit            int
	RowBudget        func(rowBytes int64) error
	// Unwatched checks every file, because the watch may not have caught up.
	Unwatched bool
	// MaxUnread is how many files ReadFacts may read before it answers. Zero
	// sets no limit.
	MaxUnread      int
	backgroundWarm bool
}

func toDeclScope(scope FileScope) declindex.Scope {
	return declindex.Scope{
		HumanAudience: scope.Audience == HumanAudience,
		IncludeHidden: scope.IncludeHidden,
	}
}

func (c *TreeStores) declManager() *declindex.Manager {
	if c == nil {
		return nil
	}
	c.declOnce.Do(func() {
		c.decl = declindex.NewManager(declindex.Host{
			DirPath:       c.declarationDirPath,
			IsRootFenced:  c.isRootFenced,
			MaxOpenStores: defaultRootRecordLimit,
			AdmitBackground: func(ctx context.Context, projectID, rootID, rootPath string) (context.Context, func(), error) {
				if c.broker == nil {
					return ctx, func() {}, nil
				}
				return admitMetadata(ctx, c.broker, backgroundwork.Request{
					Key:       projectID + ":" + rootID + ":declarations",
					Epoch:     repochange.CurrentEpoch(rootPath).Value,
					Lane:      rootPath,
					Priority:  backgroundwork.PriorityProactive,
					Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata, backgroundwork.ResourceCPU},
				})
			},
			YieldBackground: yieldMetadata,
			StampOf:         fileStampOf,
			PathAllowed: func(rel string, scope declindex.Scope) bool {
				if skippedIndexPath(rel) {
					return false
				}
				if !scope.HumanAudience && agentMetadataPath(rel) {
					return false
				}
				if !scope.IncludeHidden && hiddenIndexPath(rel) {
					return false
				}
				return true
			},
		})
	})
	return c.decl
}

func (c *TreeStores) declarationDirPath() (string, error) {
	if c.treeDir != "" {
		return filepath.Join(c.treeDir, declarationStoreDirName), nil
	}
	base, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(enginepaths.SourceCatalogCacheRootUnder(base), declarationStoreDirName), nil
}

func (c *TreeStores) isRootFenced(projectID, rootPath string) bool {
	if c == nil {
		return false
	}
	c.fencedMu.Lock()
	fenced := c.fenced[rootBinding{projectID, filepath.Clean(rootPath)}] > 0
	c.fencedMu.Unlock()
	return fenced
}

// SetDeclarationExtractor installs the default extractor used when a
// DeclarationQuery omits Extractor.
func (c *TreeStores) SetDeclarationExtractor(extractor declindex.DeclarationExtractor) {
	c.declManager().SetExtractor(extractor)
}

func (c *TreeStores) defaultDeclarationExtractor() declindex.DeclarationExtractor {
	return c.declManager().DefaultExtractor()
}

type cleanDeclIndex struct {
	reader *IndexReader
	proof  ScopeCoverageProof
}

func (i *cleanDeclIndex) Instance() uint64 { return i.proof.Instance }
func (i *cleanDeclIndex) Revision() uint64 { return i.proof.Revision }
func (i *cleanDeclIndex) Close() error     { return i.reader.Close() }

func (i *cleanDeclIndex) ValidateCoverage(ctx context.Context) (uint64, uint64, bool) {
	p, frontier, err := i.reader.ValidateScopeCoverage(ctx, ".")
	if err != nil || !p.Clean() || len(frontier) > 0 {
		return 0, 0, false
	}
	return p.Instance, p.Revision, true
}

func (i *cleanDeclIndex) DiscoverFiles(ctx context.Context, subtree string) ([]declindex.DiscoveredFile, error) {
	broadScope := FileScope{Audience: HumanAudience, IncludeHidden: true}
	var out []declindex.DiscoveredFile
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := i.reader.FilePage(ctx, broadScope, after, TreeFilePageLimit)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			break
		}
		for _, e := range entries {
			after = e.Path
			if e.IsDir || e.IsSymlink {
				continue
			}
			if !declindex.PathInSubtree(e.Path, subtree) {
				continue
			}
			out = append(out, declindex.DiscoveredFile{
				Path:            e.Path,
				RevisionKey:     declindex.CatalogMetaPrefix(e.Size, e.Modified),
				CatalogMetaOnly: true,
				Size:            e.Size,
			})
		}
		if len(entries) < TreeFilePageLimit {
			break
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Path < out[b].Path })
	return out, nil
}

// WarmDeclarations starts or coalesces a lazy background declaration scan for
// the given root. It returns immediately and never blocks the caller.
func (c *TreeStores) WarmDeclarations(ctx context.Context, projectID string, root Root, scope FileScope, extractor declindex.DeclarationExtractor) {
	if c == nil {
		return
	}
	cleaned, err := cleanRoots([]Root{root})
	if err != nil {
		return
	}
	root = cleaned[0]
	c.declManager().Warm(ctx, rootKey(projectID, root), projectID, root.ID, root.Path, extractor, func(runCtx context.Context) {
		_, _ = c.EnumerateDeclarations(runCtx, DeclarationQuery{
			ProjectID:      projectID,
			Root:           root,
			Scope:          scope,
			Extractor:      extractor,
			backgroundWarm: true,
		})
	})
}

func (c *TreeStores) toDeclQuery(ctx context.Context, req DeclarationQuery, root Root) declindex.Query {
	policy := c.policyFor(ctx, root.Path).forRoot(root)
	capturedOnDemand := policy.rootOnDemand()
	capturedScopeErr := policy.scope != nil && policy.scope.Err() != nil
	capturedIdentity := root.discoveryIdentity()
	if policy.scope != nil {
		capturedIdentity += policy.scope.Identity()
	}
	return declindex.Query{
		ProjectID:      req.ProjectID,
		RootID:         root.ID,
		RootPath:       root.Path,
		Scope:          toDeclScope(req.Scope),
		SubtreePrefix:  req.SubtreePrefix,
		Name:           req.Name,
		Prefix:         req.Prefix,
		Subseq:         req.Subseq,
		FoldCase:       req.FoldCase,
		Drafts:         req.Drafts,
		Extractor:      req.Extractor,
		Admits:         req.Admits,
		AdmitsDir:      req.AdmitsDir,
		AdmitsCacheKey: req.AdmitsCacheKey,
		Boundary:       func(dir string) string { return policy.boundaryPath(dir, true) },
		OpenCleanIndex: func(openCtx context.Context) (declindex.CleanIndex, bool) {
			// A subtree catalog settles its own epoch. It cannot prove an
			// advance of the attached root before observer delivery.
			if root.watchRoot() != root.Path {
				return nil, false
			}
			r, ok := c.openReadyIndex(openCtx, req.ProjectID, root)
			if !ok || r == nil {
				return nil, false
			}
			p, frontier, pErr := r.ValidateScopeCoverage(openCtx, ".")
			if pErr == nil && p.Clean() && len(frontier) == 0 {
				return &cleanDeclIndex{reader: r, proof: p}, true
			}
			_ = r.Close()
			return nil, false
		},
		WatchState: func(watchCtx context.Context) declindex.WatchProof {
			if watchCtx.Err() != nil || root.OnDemand || capturedOnDemand || capturedScopeErr || c.isRootFenced(req.ProjectID, root.Path) {
				return declindex.WatchProof{}
			}
			curPolicy := c.policyFor(watchCtx, root.Path).forRoot(root)
			if curPolicy.rootOnDemand() || (curPolicy.scope != nil && curPolicy.scope.Err() != nil) {
				return declindex.WatchProof{}
			}
			curIdentity := root.discoveryIdentity()
			if curPolicy.scope != nil {
				curIdentity += curPolicy.scope.Identity()
			}
			if curIdentity != capturedIdentity {
				return declindex.WatchProof{}
			}
			watchRoot := root.watchRoot()
			cov := repochange.Coverage(watchRoot)
			if !cov.Watching || !cov.Complete || cov.Faulted {
				return declindex.WatchProof{}
			}
			epoch := repochange.CurrentEpoch(root.Path)
			if epoch.BootID == "" || epoch.Value == 0 || cov.Opened.BootID != epoch.BootID || cov.Opened.Value == 0 {
				return declindex.WatchProof{}
			}
			watchEpoch := epoch
			if watchRoot != root.Path {
				if c.isRootFenced(req.ProjectID, watchRoot) || !nestedDeclarationWatched(root) {
					return declindex.WatchProof{}
				}
				watchEpoch = repochange.CurrentEpoch(watchRoot)
				if watchEpoch.BootID != epoch.BootID || watchEpoch.Value == 0 {
					return declindex.WatchProof{}
				}
			}
			return declindex.WatchProof{
				WatchRoot:      watchRoot,
				WatchEpoch:     watchEpoch.Value,
				BootID:         epoch.BootID,
				Epoch:          epoch.Value,
				Opened:         cov.Opened.Value,
				PolicyIdentity: capturedIdentity,
				Valid:          true,
			}
		},
		MaxFilesPerBatch: req.MaxFilesPerBatch,
		MaxFileBytes:     req.MaxFileBytes,
		WarmOnly:         req.WarmOnly,
		Limit:            req.Limit,
		RowBudget:        req.RowBudget,
		BackgroundWarm:   req.backgroundWarm,
	}
}

// A lexical child can resolve through a link outside the watch. Only
// accept the directory at the same relative path under the physical root.
func nestedDeclarationWatched(root Root) bool {
	rel, err := filepath.Rel(root.Within, root.Path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) || !repochange.DirWatched(root.Within, filepath.ToSlash(rel)) {
		return false
	}
	parent, err := filepath.EvalSymlinks(root.Within)
	if err != nil {
		return false
	}
	child, err := filepath.EvalSymlinks(root.Path)
	return err == nil && child == filepath.Join(parent, rel)
}

// EnumerateDeclarations returns verified source declarations for req.Root.
func (c *TreeStores) EnumerateDeclarations(ctx context.Context, req DeclarationQuery) (declindex.DeclarationResult, error) {
	if err := ctx.Err(); err != nil {
		return declindex.DeclarationResult{}, err
	}
	if c == nil {
		return declindex.DeclarationResult{}, errors.New("sourcecatalog: tree stores unavailable")
	}
	cleaned, err := cleanRoots([]Root{req.Root})
	if err != nil {
		return declindex.DeclarationResult{}, err
	}
	root := cleaned[0]
	return c.declManager().Enumerate(ctx, rootKey(req.ProjectID, root), c.toDeclQuery(ctx, req, root))
}

// ReadFacts gives read one current state of the stored facts of req's files.
// What read learned holds only when ReadFacts returns no error. The admission
// of req alone decides which files those are: the directories that the
// declaration index leaves until asked for are read as well.
func (c *TreeStores) ReadFacts(ctx context.Context, req DeclarationQuery, read func(declindex.FactSnapshot) error) (declindex.DeclarationResult, error) {
	if err := ctx.Err(); err != nil {
		return declindex.DeclarationResult{}, err
	}
	if c == nil {
		return declindex.DeclarationResult{}, errors.New("sourcecatalog: tree stores unavailable")
	}
	cleaned, err := cleanRoots([]Root{req.Root})
	if err != nil {
		return declindex.DeclarationResult{}, err
	}
	root := cleaned[0]
	if c.policyFor(ctx, root.Path).forRoot(root).rootOnDemand() {
		return declindex.DeclarationResult{}, declindex.ErrUnfilled
	}
	query := c.toDeclQuery(ctx, req, root)
	query.Boundary = nil
	if req.Unwatched {
		query.OpenCleanIndex, query.WatchState = nil, nil
	}
	return c.declManager().ReadFacts(ctx, rootKey(req.ProjectID, root), query, req.MaxUnread, read)
}

// FillFacts reads the files that req's stored facts lack in the background.
func (c *TreeStores) FillFacts(ctx context.Context, req DeclarationQuery) {
	cleaned, err := cleanRoots([]Root{req.Root})
	if c == nil || err != nil {
		return
	}
	root := cleaned[0]
	req.MaxUnread, req.backgroundWarm = 0, true
	c.declManager().Warm(ctx, rootKey(req.ProjectID, root), req.ProjectID, root.ID, root.Path, req.Extractor, func(runCtx context.Context) {
		_, _ = c.ReadFacts(runCtx, req, func(declindex.FactSnapshot) error { return nil })
	})
}

// QueryWarmDeclarationsWithSummary serves a single-snapshot warm declaration
// aggregate summary and matching prefix rows when the root is already warm and clean.
func (c *TreeStores) QueryWarmDeclarationsWithSummary(
	ctx context.Context,
	req DeclarationQuery,
	extFields, lineNumber bool,
) (declindex.WarmDeclarationPrefixResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return declindex.WarmDeclarationPrefixResult{}, false, err
	}
	if c == nil {
		return declindex.WarmDeclarationPrefixResult{}, false, nil
	}
	cleaned, err := cleanRoots([]Root{req.Root})
	if err != nil {
		return declindex.WarmDeclarationPrefixResult{}, false, err
	}
	root := cleaned[0]
	return c.declManager().QueryWarmWithSummary(ctx, rootKey(req.ProjectID, root), c.toDeclQuery(ctx, req, root), extFields, lineNumber)
}

func (c *TreeStores) invalidateDeclarations(rootPath string, paths []string) {
	c.declManager().Invalidate(func(storeRootPath string) bool {
		_, affected := treeChangesForRoot(rootPath, storeRootPath, paths)
		return affected
	})
}

func (c *TreeStores) drainDeclarations(ctx context.Context) error {
	return c.declManager().Drain(ctx)
}

func (c *TreeStores) clearDeclarationStores(ctx context.Context) {
	c.declManager().Clear(ctx)
}

func (c *TreeStores) releaseDeclarationRoot(ctx context.Context, rootPath string) {
	c.declManager().ReleaseRoot(ctx, rootPath)
}

func (c *TreeStores) suspendProjectDeclarations(projectID string) {
	c.declManager().SuspendProject(projectID)
}
