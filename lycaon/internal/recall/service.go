package recall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/search"
)

const (
	// DefaultLimit is the answer size when the caller states none.
	DefaultLimit = 20
	// MaxLimit bounds one answer. Paging is by narrowing, not by cursor: a
	// search generation expires in minutes, an agent turn need not.
	MaxLimit = 50
	// BodyInlineMaxHits is the widest answer that still carries bodies. Above
	// it the answer is snippets and facets.
	BodyInlineMaxHits = 8
	// BodyMaxLines bounds one inlined body.
	BodyMaxLines = 80
	// SnippetMaxChars bounds one snippet.
	SnippetMaxChars = 400
)

// ToolName is the agent-facing name.
const ToolName = "recall"

// Service answers recall requests over the store projection.
type Service struct {
	db      db.ReadHandle
	router  *search.Router
	dataDir string
}

// NewService builds a store-only recall service. The nil code and symbol
// executors make a stray live-source leg a failure rather than an unrequested
// tree walk.
func NewService(database db.ReadHandle, dataDir string) *Service {
	return &Service{
		db:      database,
		router:  search.NewRouter(search.NewStoreExecutor(database), nil, nil),
		dataDir: dataDir,
	}
}

// Request is one recall call.
type Request struct {
	History *HistoryRequest
	Query   string
	Widen   Widen
	Limit   int
	Caller  Caller
}

// Answer runs one recall and states a total resolution.
func (s *Service) Answer(ctx context.Context, req Request) (*Result, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("recall: service unavailable")
	}
	if req.History != nil {
		return s.history(ctx, req)
	}
	if err := validateQuery(req.Query); err != nil {
		return nil, err
	}
	scope, err := resolveScope(req.Caller, req.Widen)
	if err != nil {
		return nil, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}

	plan, err := search.CompileQuery(strings.TrimSpace(req.Query), s.compileContext(scope))
	if err != nil {
		return nil, err
	}
	// The cap is a probe: one row past the answer proves there is more. The
	// router trims it and records the limit, so truncation is read from the
	// result rather than re-derived from the count.
	if plan.Store != nil {
		plan.Store.Cap = limit + 1
	}
	result, err := s.router.Execute(ctx, plan, limit)
	if err != nil {
		return nil, err
	}

	acrossWorkers, err := s.coversWorkers(ctx, scope)
	if err != nil {
		return nil, err
	}
	out := &Result{
		ScopeStated:   scope.Stated,
		QueryStated:   statedQuery(result.Interpretation),
		Issues:        issueStrings(result.Issues),
		AcrossWorkers: acrossWorkers,
	}
	if len(out.Issues) > 0 {
		// The store is the only executor, and it returns no rows when it fails.
		out.Resolution = ResolutionExecutorDegraded
		out.Count = Count{Value: 0, Relation: RelationAtLeast}
		out.Receipt = receiptFor(req, scope, 0, 0, true)
		return out, nil
	}

	live, removed := partitionTombstones(result.Hits)
	if !queryTargetsRecall(result.Interpretation) {
		live = filterSelfReferentialRecallHits(live)
	}
	live = coalesceToolCallHits(live)
	truncated := !result.Exhaustive
	out.Removed, out.Truncated = removed, truncated

	if len(live) == 0 {
		if ledgerHits, ledgerErr := s.ledgerHandleHits(ctx, scope, result.Interpretation, limit); ledgerErr != nil {
			return nil, ledgerErr
		} else if len(ledgerHits) > 0 {
			live = ledgerHits
		}
	}
	if len(live) == 0 {
		return s.emptyResult(ctx, req, scope, out)
	}

	hits, bodyIssues := s.decorate(ctx, req.Caller, scope, live)
	out.Resolution = ResolutionMatched
	out.Hits = hits
	out.Count = Count{Value: len(hits), Relation: relationFor(truncated)}
	out.Facets = facetsFor(hits, truncated)
	if len(bodyIssues) > 0 {
		out.Resolution = ResolutionExecutorDegraded
		out.Issues = append(out.Issues, bodyIssues...)
	}
	out.Receipt = receiptFor(req, scope, len(hits), bodyBytes(hits), truncated)
	return out, nil
}

// emptyResult separates an unmatched query from an unpopulated scope.
func (s *Service) emptyResult(ctx context.Context, req Request, scope Scope, out *Result) (*Result, error) {
	out.Count = Count{Value: 0, Relation: relationFor(out.Truncated)}
	out.Receipt = receiptFor(req, scope, 0, 0, out.Truncated)

	if out.Removed > 0 {
		out.Resolution = ResolutionRecordDeleted
		return out, nil
	}
	populated, err := s.scopePopulated(ctx, scope)
	if err != nil {
		return nil, err
	}
	if !populated {
		out.Resolution = ResolutionScopeEmpty
		return out, nil
	}
	out.Resolution = ResolutionNoMatchInScope
	return out, nil
}

func (s *Service) compileContext(scope Scope) search.CompileContext {
	return search.CompileContext{
		OriginProjectID:  scope.ProjectID,
		ProjectScope:     scope.ProjectID,
		SessionScope:     scope.Sessions,
		RootSessionScope: scope.RootSession,
		StoreOnly:        true,
		// Tombstones are partitioned out below rather than filtered in SQL, so a
		// deleted record stays distinguishable from one that never existed.
		IncludeTombstoned: true,
		Budget:            search.BudgetInteractive,
	}
}

// scopePopulated runs only when a query matched nothing.
func (s *Service) scopePopulated(ctx context.Context, scope Scope) (bool, error) {
	where := []string{"tombstoned = 0"}
	scopeWhere, args := scope.ScopeSQL("project_id", "session_id", "root_session_id")
	where = append(where, scopeWhere...)
	query := "SELECT EXISTS(SELECT 1 FROM evidence_index WHERE " + strings.Join(where, " AND ") + ")"
	var exists int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&exists); err != nil {
		return false, fmt.Errorf("recall: probe scope: %w", err)
	}
	return exists != 0, nil
}

// coversWorkers reports whether scope has results of workers, so that naming
// one can narrow a search. The index keeps them after the worker's session.
func (s *Service) coversWorkers(ctx context.Context, scope Scope) (bool, error) {
	if scope.Role == RoleWorker {
		return false, nil
	}
	where, args := scope.ScopeSQL("project_id", "session_id", "root_session_id")
	where = append(where, "session_id != root_session_id")
	var covers bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM evidence_index WHERE "+strings.Join(where, " AND ")+")", args...).Scan(&covers); err != nil {
		return false, fmt.Errorf("recall: probe workers: %w", err)
	}
	return covers, nil
}

func partitionTombstones(hits []search.Hit) (live []search.Hit, removed int) {
	live = make([]search.Hit, 0, len(hits))
	for _, h := range hits {
		if h.Tombstoned {
			removed++
			continue
		}
		live = append(live, h)
	}
	return live, removed
}

func relationFor(truncated bool) string {
	if truncated {
		return RelationAtLeast
	}
	return RelationExact
}

func issueStrings(issues []search.Issue) []string {
	out := make([]string, 0, len(issues))
	for _, issue := range issues {
		if issue.Reason == search.IssueExecutorError {
			out = append(out, issue.Executor+": executor_error")
		}
	}
	return out
}

func statedQuery(in search.SearchInterpretation) string {
	parts := make([]string, 0, len(in.Filters)+len(in.FTSTerms))
	for _, f := range in.Filters {
		part := f.Field + ":" + f.Value
		if f.Negated {
			part = "NOT " + part
		}
		parts = append(parts, part)
	}
	for _, term := range in.FTSTerms {
		parts = append(parts, `"`+term+`"`)
	}
	return strings.Join(parts, " AND ")
}

func facetsFor(hits []Hit, truncated bool) *Facets {
	f := &Facets{
		ByWorker:   map[string]int{},
		ByAgent:    map[string]int{},
		ByLeg:      map[string]int{},
		ByKind:     map[string]int{},
		ByTool:     map[string]int{},
		Exhaustive: !truncated,
	}
	for _, h := range hits {
		countInto(f.ByWorker, h.Worker)
		countInto(f.ByAgent, h.AgentType)
		countInto(f.ByLeg, h.LegID)
		countInto(f.ByKind, h.Kind)
		countInto(f.ByTool, h.Tool)
	}
	return f
}

func countInto(m map[string]int, key string) {
	if key = strings.TrimSpace(key); key != "" {
		m[key]++
	}
}

func bodyBytes(hits []Hit) int {
	total := 0
	for _, h := range hits {
		for _, line := range h.Body {
			total += len(line)
		}
		total += len(h.Snippet)
	}
	return total
}

func receiptFor(req Request, scope Scope, paths, bytes int, truncated bool) Receipt {
	return Receipt{
		Tool:          ToolName,
		PathsTouched:  paths,
		BytesReturned: bytes,
		Truncated:     truncated,
		ScopeHash:     scopeHash(req.Query, scope),
	}
}

func scopeHash(query string, scope Scope) string {
	sessions := append([]string(nil), scope.Sessions...)
	sort.Strings(sessions)
	sum := sha256.Sum256([]byte(strings.Join(append([]string{
		strings.TrimSpace(query), string(scope.Widen), scope.ProjectID, scope.RootSession,
	}, sessions...), "\x00")))
	return hex.EncodeToString(sum[:8])
}
