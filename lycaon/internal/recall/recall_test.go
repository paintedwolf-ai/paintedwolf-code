package recall_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	coordinatorSession = "coord-1"
	workerSession      = "worker-1"
	siblingSession     = "worker-2"
	projectID          = testdbseed.DefaultProjectID
)

type fixture struct {
	db      db.ReadHandle
	svc     *recall.Service
	dataDir string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))

	testdbseed.InsertSessionWithRoot(t, sqlDB, coordinatorSession, projectID, dir)
	insertChild(t, sqlDB, workerSession, coordinatorSession, "scout")
	insertChild(t, sqlDB, siblingSession, coordinatorSession, "implementer")

	svc := recall.NewService(sqlDB, dir)
	return &fixture{db: sqlDB, svc: svc, dataDir: dir}
}

func insertChild(t *testing.T, sqlDB db.Handle, id, parent, agent string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO sessions (id, project_id, owner_person_id, posture, status, agent_type, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?, ?, COALESCE(?4, ?1), CASE WHEN ?4 IS NULL THEN 'agent' END)
	`, id, projectID, agent, parent, now, now, now)
	testutil.FailErr(t, "insert child session", err)
}

func (f *fixture) seed(t *testing.T, rows ...search.IndexRow) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.db.BeginTx(ctx, nil)
	testutil.FailErr(t, "BeginTx", err)
	for i := range rows {
		rows[i].ProjectID = projectID
		if rows[i].TS == "" {
			rows[i].TS = time.Now().UTC().Format(time.RFC3339)
		}
	}
	testutil.FailErr(t, "upsert rows", search.NewStore().UpsertRows(ctx, tx, rows))
	testutil.FailErr(t, "Commit", tx.Commit())
}

func evidenceRow(id, sessionID, handle, path, snippet string) search.IndexRow {
	return search.IndexRow{
		ID:        id,
		Source:    search.SourceTool,
		HitKind:   search.HitKindEvidence,
		SessionID: sessionID,
		Handle:    handle,
		Kind:      "read",
		Path:      path,
		Snippet:   snippet,
	}
}

func (f *fixture) search(t *testing.T, top recordrelations.Topology, equal map[string]any, limit int64) ([]recordrelations.SearchRow, []recordrelations.Incomplete, error) {
	t.Helper()
	readers := &recordrelations.Readers{}
	f.svc.BindRelations(readers, recall.RelationCaller{ProjectID: projectID, Topology: top})
	req := recordrelations.Request{Equal: equal}
	if limit > 0 {
		req.First = &recordrelations.First{By: []recordrelations.Order{{Column: "rank"}}, Count: limit}
	}
	return readers.Search(t.Context(), req)
}

// found returns the handles that answer a query, the best match first.
func (f *fixture) found(t *testing.T, top recordrelations.Topology, query string) []string {
	t.Helper()
	rows, gaps, err := f.search(t, top, map[string]any{"query": query}, 0)
	testutil.FailErr(t, "search "+query, err)
	if len(gaps) != 0 {
		t.Fatalf("search %s: gaps %v", query, gaps)
	}
	handles := make([]string, len(rows))
	for i, row := range rows {
		if row.Rank != int64(i+1) {
			t.Fatalf("search %s: row %d has rank %d", query, i+1, row.Rank)
		}
		handles[i] = deref(row.HandleId)
	}
	return handles
}

func coordinator() recordrelations.Topology {
	return recordrelations.Topology{SessionID: coordinatorSession, ChildWorkerSessions: map[string]string{"w1": workerSession}}
}

func worker(sessionID string) recordrelations.Topology {
	return recordrelations.Topology{SessionID: sessionID, IsWorker: true, WorkerID: "w1", RootSessionID: coordinatorSession}
}

// A coordinator finds what its finished worker saw, and a worker finds only its
// own rows.
func TestSearchStaysInTheReadersScope(t *testing.T) {
	f := newFixture(t)
	f.seed(t,
		evidenceRow("e1", siblingSession, "read#1", "a.go", "sibling observation"),
		evidenceRow("e2", coordinatorSession, "read#2", "b.go", "coordinator observation"),
		evidenceRow("e3", workerSession, "read#3", "c.go", "own observation"),
	)
	rows, _, err := f.search(t, coordinator(), map[string]any{"query": "own"}, 0)
	testutil.FailErr(t, "search", err)
	if len(rows) != 1 || rows[0].SessionId != workerSession || deref(rows[0].WorkerId) != "w1" || deref(rows[0].HandleId) != "read#3" || deref(rows[0].Path) != "c.go" {
		t.Fatalf("the coordinator finds %+v, want the row of its worker", rows)
	}
	if got := f.found(t, coordinator(), "observation"); !slices.Equal(slices.Sorted(slices.Values(got)), []string{"read#2", "read#3"}) {
		t.Errorf("the coordinator finds %v, want its own row and the one of its worker", got)
	}
	if got := f.found(t, worker(workerSession), "observation"); !slices.Equal(got, []string{"read#3"}) {
		t.Errorf("the worker finds %v, want its own row", got)
	}
	if rows, _, err := f.search(t, worker(workerSession), map[string]any{"query": "observation", "scope": "project"}, 0); err == nil && len(rows) != 1 {
		t.Errorf("the worker widened its search to %d rows", len(rows))
	}
}

// Every word must occur, and a row that says more of them comes first.
func TestSearchRanksTheBestMatchFirst(t *testing.T) {
	f := newFixture(t)
	f.seed(t,
		evidenceRow("e1", workerSession, "read#1", "a.go", "login is mentioned once in a long line about sessions, cookies, headers and a timeout of the proxy"),
		evidenceRow("e2", workerSession, "read#2", "b.go", "login timeout login timeout"),
		evidenceRow("e3", workerSession, "read#3", "c.go", "login without the other word"),
	)
	if got := f.found(t, coordinator(), "login timeout"); !slices.Equal(got, []string{"read#2", "read#1"}) {
		t.Errorf("found %v, want read#2 then read#1", got)
	}
	if got := f.found(t, coordinator(), "login NOT timeout"); !slices.Equal(got, []string{"read#3"}) {
		t.Errorf("found %v, want read#3", got)
	}
}

// Content of a deleted session is found by nobody and is gone from the index.
func TestSearchForgetsADeletedSession(t *testing.T) {
	f := newFixture(t)
	f.seed(t, evidenceRow("e1", workerSession, "read#3", "a.go", "the observation"))
	tx, err := f.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "BeginTx", err)
	_, _, delErr := db.DeleteSessionTreeOnly(t.Context(), tx, workerSession)
	testutil.FailErr(t, "DeleteSessionTree", delErr)
	testutil.FailErr(t, "Commit", tx.Commit())
	for _, query := range []string{"handle:read#3", "observation"} {
		if got := f.found(t, coordinator(), query); len(got) != 0 {
			t.Errorf("%s finds %v of a deleted session", query, got)
		}
	}
	var left int
	testutil.FailErr(t, "index probe", f.db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM evidence_fts WHERE evidence_fts MATCH 'observation'`).Scan(&left))
	if left != 0 {
		t.Errorf("deleted content is still in the index: %d rows", left)
	}
}

// The files as they are now are not in the records, so a query for them is
// refused, also inside a group or behind NOT.
func TestSearchRefusesLiveCode(t *testing.T) {
	f := newFixture(t)
	f.seed(t, evidenceRow("e1", workerSession, "read#1", "internal/recall/query.go", "needle observation"))
	refused := map[string]api.SearchHitKind{
		"needle NOT kind:code": api.SearchHitKindCode, "needle NOT kind:file": api.SearchHitKindFile, "needle NOT kind:symbol": api.SearchHitKindSymbol,
		"KIND:SYMBOL needle": api.SearchHitKindSymbol, "(kind:evidence OR kind:symbol) needle": api.SearchHitKindSymbol,
		"kind:message AND (needle OR kind:file)": api.SearchHitKindFile, "NOT (kind:code AND needle)": api.SearchHitKindCode,
	}
	for _, kind := range api.AllSearchHitKindValues() {
		if query := "kind:" + string(kind) + " needle"; kind.IsCodeLeg() {
			refused[query] = kind
		} else if got := f.found(t, coordinator(), query); len(got) != map[bool]int{true: 1}[kind == api.SearchHitKindEvidence] {
			t.Errorf("%s finds %v", query, got)
		}
	}
	for query, kind := range refused {
		_, _, err := f.search(t, coordinator(), map[string]any{"query": query}, 0)
		coded, ok := errors.AsType[recordrelations.CodedError](err)
		if !ok || coded.RejectCode() != policycode.RecallLiveCodeNotInScope || coded.RejectData()["kind"] != string(kind) {
			t.Errorf("%s: %v, want the refusal of kind %s", query, err, kind)
		}
	}
	if got := f.found(t, coordinator(), "needle NOT kind:message"); len(got) != 1 {
		t.Errorf("a store kind behind NOT finds %v", got)
	}
}

func TestSearchSaysWhatItCannotRead(t *testing.T) {
	f := newFixture(t)
	for _, query := range []string{"before:yesterdayish x"} {
		_, _, err := f.search(t, coordinator(), map[string]any{"query": query}, 0)
		if coded, ok := errors.AsType[recordrelations.CodedError](err); !ok || coded.RejectCode() != policycode.RecallQueryInvalid {
			t.Errorf("%s: %v, want an unreadable query", query, err)
		}
	}
	if _, _, err := f.search(t, coordinator(), nil, 0); err == nil {
		t.Error("a search without a query has an answer")
	}
	_, err := f.db.ExecContext(t.Context(), `DROP TABLE evidence_index`)
	testutil.FailErr(t, "drop index", err)
	if rows, _, err := f.search(t, coordinator(), map[string]any{"query": "x"}, 0); err == nil {
		t.Errorf("a failed index reads as %d rows", len(rows))
	}
}

// The host's own bound is a gap of the answer; the statement's LIMIT is not.
func TestSearchStatesItsBound(t *testing.T) {
	f := newFixture(t)
	rows := make([]search.IndexRow, 205)
	for i := range rows {
		rows[i] = evidenceRow(fmt.Sprint("e", i), workerSession, fmt.Sprint("read#", i+1), "a.go", "needle observation")
	}
	f.seed(t, rows...)
	for limit, want := range map[int64]struct{ rows, gaps int }{0: {200, 1}, 2: {2, 0}} {
		got, gaps, err := f.search(t, coordinator(), map[string]any{"query": "needle"}, limit)
		testutil.FailErr(t, "search", err)
		if len(got) < want.rows || limit == 0 && len(got) != want.rows || len(gaps) != want.gaps {
			t.Errorf("limit %d: %d rows with gaps %v, want %+v", limit, len(got), gaps, want)
		}
	}
}

func (f *fixture) nameWorker(t *testing.T, name, sessionID string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO workers (
		id, project_id, session_id, name, agent_type, scope_mode, charter_json, child_session_id, operation_id, created_at, updated_at
	) VALUES ('w-' || ?1, ?2, ?3, ?1, 'repo-researcher', 'read', '{"goal":"survey"}', ?4, 'op-' || ?1, ?5, ?5)`,
		name, projectID, coordinatorSession, sessionID, now)
	testutil.FailErr(t, "insert worker", err)
}

// A coordinator knows its workers by name, and a name finds every round of the
// worker, also after its role changed.
func TestAWorkersNameFindsItsRows(t *testing.T) {
	f := newFixture(t)
	f.nameWorker(t, "surveyor", workerSession)
	f.nameWorker(t, "fixer", siblingSession)
	leg := evidenceRow("e-leg", workerSession, "read#2", "b.go", "a finding of the leg")
	leg.LegID = "review"
	f.seed(t, evidenceRow("e1", workerSession, "read#1", "a.go", "a finding"), leg, evidenceRow("e2", siblingSession, "read#3", "c.go", "a finding"))
	_, err := f.db.ExecContext(t.Context(), `UPDATE sessions SET agent_type = 'implementer' WHERE id = ?`, workerSession)
	testutil.FailErr(t, "change the role", err)
	both := coordinator()
	both.ChildWorkerSessions["w2"] = siblingSession
	for query, want := range map[string]int{
		"worker:surveyor": 2, "leg:surveyor": 2, "leg:surveyor kind:evidence": 2, "leg:review": 1, "leg:fixer finding": 1, "finding NOT leg:surveyor": 1, "worker:scout": 0,
	} {
		if got := f.found(t, both, query); len(got) != want {
			t.Errorf("%s finds %v, want %d", query, got, want)
		}
	}
	if got := f.found(t, worker(workerSession), "worker:fixer"); len(got) != 0 {
		t.Errorf("a worker finds its peer's rows: %v", got)
	}
}
