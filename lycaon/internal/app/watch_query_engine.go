package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

func (b *serveBuilder) wireWatchQueryEngine() (*queryengine.Engine, error) {
	if b.storage.Database == nil {
		return nil, nil
	}
	catalog := queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		DeliveryEffects: map[string][]sqlshape.DeliveryEffect{
			"session_wake": {
				{Relation: "messages"},
				{Relation: "message_parts"},
				{Relation: "watches"},
				{Relation: "watch_history"},
			},
		},
	})
	screenFn := func(text string) string {
		if b.security != nil && b.security.Matcher != nil {
			return b.security.Matcher.RedactString(b.startup.ctx, text)
		}
		return text
	}
	retained := queryengine.NewSQLRetainedBodyStore(b.storage.Database, nil, screenFn)
	store := queryengine.NewSQLStoreWithRetained(b.storage.Database, retained)
	arbiter := queryengine.NewSQLDeliveryArbiter(b.storage.Database, nil)
	evaluator := &appWatchQueryEvaluator{
		database: b.storage.Database,
	}
	keyProvider := newAppWatchKeyProvider(b.identity.Token)
	routeResolver := func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, bool) {
		if sub == nil {
			return queryengine.RouteContext{}, false
		}
		if b.storage.Sessions != nil && b.storage.Sessions.Sessions != nil && sub.Route.SessionID != "" {
			sess, err := b.storage.Sessions.Sessions.Get(ctx, sub.Route.SessionID)
			if err != nil || sess == nil || sess.ID != sub.Route.SessionID {
				return queryengine.RouteContext{}, false
			}
		}
		if sub.Route.SessionID == "" || sub.Route.OwnerID == "" || sub.Route.VisibilityFingerprint == "" {
			return queryengine.RouteContext{}, false
		}
		return sub.Route, true
	}

	engine := queryengine.NewEngine(queryengine.Config{
		Clock:         watch.RealClock{},
		Catalog:       catalog,
		Evaluator:     evaluator,
		KeyProvider:   keyProvider,
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arbiter,
		RouteResolver: routeResolver,
	})

	if b.execution.Host != nil && b.execution.Host.Commands != nil {
		b.execution.Host.Commands.SetWatchBuiltins(func(tc tools.ToolContext) command.WatchBuiltinPort {
			route := routeFromToolContext(tc)
			return &command.EngineWatchPort{
				Engine:  engine,
				Arbiter: arbiter,
				Route:   route,
				RouteFunc: func(ctx context.Context) (queryengine.RouteContext, error) {
					if b.storage.Sessions != nil && b.storage.Sessions.Sessions != nil && route.SessionID != "" {
						sess, err := b.storage.Sessions.Sessions.Get(ctx, route.SessionID)
						if err != nil || sess == nil || sess.ID != route.SessionID {
							return queryengine.RouteContext{}, queryengine.ErrAuthorityUnavailable
						}
					}
					return route, nil
				},
				RecordsDB:   tc.Host.Databases != nil,
				Destination: "session_wake",
			}
		})
		b.execution.Host.Commands.SetProgramMaxSleep(func(_ context.Context, _ string) time.Duration {
			sec := b.settings.SessionLimits.CoordinatorMaxSleepSec
			if sec <= 0 {
				return 0
			}
			return time.Duration(sec) * time.Second
		})
	}

	if b.startup.ctx != nil && b.startup.resources != nil {
		pumpCtx, cancelPump := context.WithCancel(b.startup.ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-pumpCtx.Done():
					return
				case <-ticker.C:
					engine.StepDueDeadlines(pumpCtx)
					engine.StepScheduler(pumpCtx)
				}
			}
		}()
		b.startup.resources.Track("watch-query-engine", 70, func(context.Context) error {
			cancelPump()
			<-done
			return nil
		})
	}

	return engine, nil
}

func routeFromToolContext(tc tools.ToolContext) queryengine.RouteContext {
	ownerID := tc.Identity.WorkerJobID
	if ownerID == "" {
		ownerID = tc.Identity.SessionID
	}
	rootIDs := make([]string, 0, len(tc.Source.Roots))
	for _, r := range tc.Source.Roots {
		if r.ID != "" {
			rootIDs = append(rootIDs, r.ID)
		} else if r.Path != "" {
			rootIDs = append(rootIDs, r.Path)
		}
	}
	slices.Sort(rootIDs)
	h := sha256.New()
	h.Write([]byte(tc.Identity.ProjectID))
	h.Write([]byte{0})
	h.Write([]byte(tc.Identity.SessionID))
	h.Write([]byte{0})
	h.Write([]byte(ownerID))
	h.Write([]byte{0})
	h.Write([]byte(tc.Source.ActiveRootID))
	h.Write([]byte{0})
	if tc.Source.ReadOnly {
		h.Write([]byte("ro"))
	} else {
		h.Write([]byte("rw"))
	}
	for _, id := range rootIDs {
		h.Write([]byte{0})
		h.Write([]byte(id))
	}
	return queryengine.RouteContext{
		ProjectID:             tc.Identity.ProjectID,
		SessionID:             tc.Identity.SessionID,
		OwnerID:               ownerID,
		Role:                  tc.ProfileID(),
		VisibilityFingerprint: hex.EncodeToString(h.Sum(nil)),
		WorkspaceID:           tc.Source.ActiveRootID,
	}
}

type appWatchKeyProvider struct {
	mu  sync.Mutex
	key []byte
}

func newAppWatchKeyProvider(token string) *appWatchKeyProvider {
	var key []byte
	if token != "" {
		sum := sha256.Sum256([]byte("paintedwolf-watch-root-v1:" + token))
		key = sum[:]
	} else {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	return &appWatchKeyProvider{key: key}
}

func (p *appWatchKeyProvider) HostWatchKey() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.key) == 0 {
		return nil, errors.New("watch root key unavailable")
	}
	out := make([]byte, len(p.key))
	copy(out, p.key)
	return out, nil
}

// appWatchQueryEvaluator bridges queryengine.SourceEvaluator to the host SQLite
// revision tables and sqlshape structural authorization.
type appWatchQueryEvaluator struct {
	database *db.Store
}

var _ queryengine.SourceEvaluator = (*appWatchQueryEvaluator)(nil)

func (e *appWatchQueryEvaluator) Authorize(_ context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	if route.SessionID == "" || route.OwnerID == "" || route.VisibilityFingerprint == "" {
		return sqlshape.AuthorizerFacts{}, queryengine.ErrAuthorityUnavailable
	}
	tokens, err := sqlshape.Lex(req.SQL)
	if err != nil {
		return sqlshape.AuthorizerFacts{Compiled: false, CompileError: err.Error()}, nil
	}
	facts := sqlshape.AuthorizerFacts{Compiled: true}
	ast, parseErr := sqlshape.ParseStrict(tokens)
	if parseErr == nil && ast != nil {
		seenSchema := map[string]bool{}
		for _, br := range ast.Branches {
			collectAuthorizerFactsFromBranch(br, &facts, seenSchema)
		}
		return facts, nil
	}
	// Fallback token scan for non-strict SELECT forms.
	seenSchema := map[string]bool{}
	for i := 0; i < len(tokens); i++ {
		if tokens[i].Kind == sqlshape.TokIdent && (tokens[i].Upper == "FROM" || tokens[i].Upper == "JOIN") && i+1 < len(tokens) {
			next := tokens[i+1]
			if next.Kind != sqlshape.TokIdent {
				continue
			}
			schema := "main"
			rel := strings.ToLower(next.Value)
			if i+3 < len(tokens) && tokens[i+2].Raw == "." && tokens[i+3].Kind == sqlshape.TokIdent {
				schema = strings.ToLower(next.Value)
				rel = strings.ToLower(tokens[i+3].Value)
			}
			if schema == "temp" {
				facts.TempObjects = append(facts.TempObjects, rel)
			} else {
				facts.Reads = append(facts.Reads, sqlshape.AuthorizerRead{Schema: schema, Relation: rel})
				if !seenSchema[schema] {
					seenSchema[schema] = true
					facts.Schemas = append(facts.Schemas, schema)
				}
			}
		}
	}
	return facts, nil
}

func collectAuthorizerFactsFromBranch(br *sqlshape.SelectBranch, facts *sqlshape.AuthorizerFacts, seenSchema map[string]bool) {
	if br == nil {
		return
	}
	addTable := func(tr sqlshape.TableRef) {
		schema := strings.ToLower(strings.TrimSpace(tr.Schema))
		if schema == "" {
			schema = "main"
		}
		rel := strings.ToLower(strings.TrimSpace(tr.Name))
		if rel == "" {
			return
		}
		if schema == "temp" {
			facts.TempObjects = append(facts.TempObjects, rel)
			return
		}
		facts.Reads = append(facts.Reads, sqlshape.AuthorizerRead{Schema: schema, Relation: rel})
		if !seenSchema[schema] {
			seenSchema[schema] = true
			facts.Schemas = append(facts.Schemas, schema)
		}
	}
	if br.From != nil {
		addTable(*br.From)
	}
	for _, j := range br.Joins {
		addTable(j.Table)
		collectAuthorizerFactsFromExpr(j.On, facts, seenSchema)
	}
	for _, item := range br.Columns {
		collectAuthorizerFactsFromExpr(item.Expr, facts, seenSchema)
	}
	collectAuthorizerFactsFromExpr(br.Where, facts, seenSchema)
	collectAuthorizerFactsFromExpr(br.Having, facts, seenSchema)
}

func collectAuthorizerFactsFromExpr(expr sqlshape.Expr, facts *sqlshape.AuthorizerFacts, seenSchema map[string]bool) {
	if expr == nil {
		return
	}
	switch n := expr.(type) {
	case sqlshape.FuncCallExpr:
		facts.Functions = append(facts.Functions, strings.ToLower(n.Name))
		for _, a := range n.Args {
			collectAuthorizerFactsFromExpr(a, facts, seenSchema)
		}
	case sqlshape.UnaryExpr:
		collectAuthorizerFactsFromExpr(n.Expr, facts, seenSchema)
	case sqlshape.BinaryExpr:
		collectAuthorizerFactsFromExpr(n.Left, facts, seenSchema)
		collectAuthorizerFactsFromExpr(n.Right, facts, seenSchema)
	case sqlshape.IsNullExpr:
		collectAuthorizerFactsFromExpr(n.Expr, facts, seenSchema)
	case sqlshape.InListExpr:
		collectAuthorizerFactsFromExpr(n.Expr, facts, seenSchema)
		for _, item := range n.List {
			collectAuthorizerFactsFromExpr(item, facts, seenSchema)
		}
	case sqlshape.BetweenExpr:
		collectAuthorizerFactsFromExpr(n.Expr, facts, seenSchema)
		collectAuthorizerFactsFromExpr(n.Low, facts, seenSchema)
		collectAuthorizerFactsFromExpr(n.High, facts, seenSchema)
	case sqlshape.ExistsExpr:
		collectAuthorizerFactsFromBranch(n.Query, facts, seenSchema)
	}
}

func (e *appWatchQueryEvaluator) ReadWatermark(ctx context.Context, tx *sql.Tx, _ queryengine.RouteContext, analysis *sqlshape.Analysis) (queryengine.PositionVector, queryengine.OccurrenceWatermark, error) {
	pos := queryengine.NewPositionVector()
	if analysis == nil || len(analysis.RevisionInputs) == 0 {
		return pos, queryengine.OccurrenceWatermark{}, nil
	}
	tables := make([]string, 0, len(analysis.RevisionInputs))
	for _, inp := range analysis.RevisionInputs {
		if inp.Table != "" {
			tables = append(tables, inp.Table)
		}
	}
	var revs map[string]int64
	if tx != nil {
		var err error
		revs, err = db.ReadTableRevisions(ctx, tx, tables)
		if err != nil {
			return pos, queryengine.OccurrenceWatermark{}, err
		}
	} else if e.database != nil {
		rtx, err := e.database.BeginReadTx(ctx)
		if err != nil {
			return pos, queryengine.OccurrenceWatermark{}, err
		}
		revs, err = db.ReadTableRevisions(ctx, rtx, tables)
		_ = rtx.Rollback()
		if err != nil {
			return pos, queryengine.OccurrenceWatermark{}, err
		}
	}
	for _, inp := range analysis.RevisionInputs {
		key := queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}
		pos.Entries[key] = revs[strings.ToLower(inp.Table)]
	}
	return pos, queryengine.OccurrenceWatermark{}, nil
}

func (e *appWatchQueryEvaluator) Evaluate(ctx context.Context, route queryengine.RouteContext, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	pos, _, err := e.ReadWatermark(ctx, nil, route, sub.Analysis)
	if err != nil {
		return queryengine.EvalSnapshot{}, err
	}
	return queryengine.EvalSnapshot{
		Complete:              true,
		Position:              pos,
		VisibilityFingerprint: route.VisibilityFingerprint,
		WallClock:             time.Now().UTC(),
	}, nil
}

func (e *appWatchQueryEvaluator) ValidateBasis(_ context.Context, route queryengine.RouteContext, snap queryengine.EvalSnapshot) (bool, error) {
	if snap.VisibilityFingerprint != "" && snap.VisibilityFingerprint != route.VisibilityFingerprint {
		return false, nil
	}
	return true, nil
}

func (e *appWatchQueryEvaluator) RegisterObservedInterest(_ context.Context, _ string, _ []sqlshape.RevisionInput) (map[queryengine.StoreKey]int64, error) {
	return nil, nil
}

func (e *appWatchQueryEvaluator) ReleaseObservedInterest(_ context.Context, _ string) error {
	return nil
}

func (e *appWatchQueryEvaluator) CheckKnownKeys(_ context.Context, _ queryengine.RouteContext, _ *sqlshape.Analysis) (map[string]bool, error) {
	return nil, nil
}
