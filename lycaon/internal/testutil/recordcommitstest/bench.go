// Package recordcommitstest runs record commits against a real main database,
// with services that count what they change independently of the record.
package recordcommitstest

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	// Findings settles at commit and Resources at the end of the call.
	Findings  = "findings"
	Resources = "resources"
)

// Bench is one main database and the store a host binds to it.
type Bench struct {
	Faults Faults
	// Roots, Refuse and After apply to the stores Open makes.
	Roots recordcommits.Roots
	// Refuse decides a service's requests when it returns a typed refusal.
	Refuse func(service string, requests []recordrelations.WriteRequest) error
	After  recordcommits.After
	// Serve replaces a service with one that wraps it.
	Serve func(name string, base recordcommits.Service) recordcommits.Service
	// Missing names services the host does not have.
	Missing map[string]bool
	// Services are more services the host has.
	Services map[string]recordcommits.Service
	// Owed sees what each validation is told that earlier commits still owe.
	Owed  func(service string, owed recordcommits.Owed)
	Store *recordcommits.Store
	// Untrusted marks every saved finding as text this app did not author.
	Untrusted bool

	t      testing.TB
	path   string
	plain  *db.Store
	handle *sql.DB
	minted atomic.Int64
}

// New creates the database with the sessions and opens a store on it.
func New(t testing.TB, sessions ...string) *Bench {
	t.Helper()
	b := &Bench{t: t, path: filepath.Join(t.TempDir(), "main.db")}
	b.plain = testdbfixture.OpenPath(t, b.path)
	for _, id := range sessions {
		testdbseed.InsertSession(t, b.plain, id, testdbseed.DefaultProjectID)
	}
	// The effects table has no unique key, so a repeated effect is a second row.
	for _, ddl := range []string{
		`CREATE TABLE bench_effects (n INTEGER PRIMARY KEY, session_id TEXT NOT NULL, operation_id TEXT NOT NULL, service TEXT NOT NULL, op TEXT NOT NULL, row TEXT NOT NULL)`,
		`CREATE TABLE bench_findings (finding_id TEXT PRIMARY KEY, summary TEXT, body TEXT, ref TEXT)`,
	} {
		_, err := b.plain.ExecContext(t.Context(), ddl)
		testutil.FailErr(t, "create bench table", err)
	}
	b.Open()
	t.Cleanup(b.Close)
	return b
}

// Open replaces the store with one a newly started host would have.
func (b *Bench) Open() {
	b.t.Helper()
	if b.handle != nil {
		_ = b.handle.Close()
	}
	inner, err := sqlite.NewConnector("file:" + b.path + "?_txlock=immediate&_pragma=foreign_keys(on)&_pragma=busy_timeout(10000)&_pragma=synchronous(normal)")
	testutil.FailErr(b.t, "main database connector", err)
	b.handle = sql.OpenDB(connector{inner, &b.Faults})
	b.Faults.Arm(0, NoFault)
	b.Store = b.NewStore()
}

// DB is the main database without faults.
func (b *Bench) DB() *db.Store { return b.plain }

// Close closes the store's database. A bubble that opened it closes it.
func (b *Bench) Close() { _ = b.handle.Close() }

// NewStore returns another store on the open database, as another host run.
func (b *Bench) NewStore() *recordcommits.Store {
	services := map[string]recordcommits.Service{}
	maps.Copy(services, b.Services)
	for _, name := range []string{Findings, Resources} {
		if !b.Missing[name] {
			services[name] = service{b, name}
			if b.Serve != nil {
				services[name] = b.Serve(name, services[name])
			}
		}
	}
	return recordcommits.New(b.handle, db.New(b.handle), recordcommits.Options{Services: services, Roots: b.Roots, After: b.After})
}

// NoRules is a project and a posture without a rule about rows.
func NoRules(context.Context, string, recordrelations.WriteOperation, map[string]any) error {
	return nil
}

// Service is the bench's service of that name, for a store that binds it itself.
func (b *Bench) Service(name string) recordcommits.Service { return service{b, name} }

type service struct {
	b    *Bench
	name string
}

func (s service) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	return recordcommits.Act{Args: r.Values}, nil
}

func (s service) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, owed recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	if s.b.Owed != nil {
		s.b.Owed(s.name, owed)
	}
	if s.b.Refuse == nil {
		return nil
	}
	return s.b.Refuse(s.name, requests)
}

func (s service) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	rows := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		rows[i] = recordcommits.RowResult{RowID: rowName(r), Changed: true}
		if _, err := tx.ExecContext(ctx, `INSERT INTO bench_effects (session_id, operation_id, service, op, row) VALUES (?,?,?,?,?)`,
			c.SessionID, c.OperationID, s.name, string(r.Op), rowName(r)); err != nil {
			return nil, err
		}
		if s.name != Findings {
			continue
		}
		var err error
		switch r.Op {
		case recordrelations.RequestInsert:
			_, err = tx.ExecContext(ctx, `INSERT INTO bench_findings VALUES (?,?,?,?)`, r.ID, r.Values["summary"], r.Values["body"], r.Values["ref"])
		case recordrelations.RequestUpdate:
			_, err = tx.ExecContext(ctx, `UPDATE bench_findings SET summary=?, body=?, ref=? WHERE finding_id=?`, r.Values["summary"], r.Values["body"], r.Values["ref"], r.Before["finding_id"])
		case recordrelations.RequestDelete:
			_, err = tx.ExecContext(ctx, `DELETE FROM bench_findings WHERE finding_id=?`, r.Before["finding_id"])
		}
		if err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func rowName(r recordrelations.WriteRequest) string {
	values := r.Values
	if r.Op == recordrelations.RequestDelete {
		values = r.Before
	}
	for _, column := range []string{"summary", "name"} {
		if v, ok := values[column].(string); ok {
			return v
		}
	}
	return ""
}

// Effects lists the rows a service applied for an operation, in order. An empty
// operation lists every operation.
func (b *Bench) Effects(service, operation string) []string {
	b.t.Helper()
	return b.strings(`SELECT row FROM bench_effects WHERE service=? AND (?2='' OR operation_id=?2) ORDER BY n`, service, operation)
}

// Unsettled lists the state and set-aside reason of every unfinished record.
func (b *Bench) Unsettled() []string {
	b.t.Helper()
	return b.strings(`SELECT state || ':' || set_aside FROM record_commits WHERE state != 'settled' ORDER BY operation_id, position`)
}

// Records counts the records an operation has.
func (b *Bench) Records(operation string) int {
	b.t.Helper()
	return len(b.strings(`SELECT state FROM record_commits WHERE operation_id=?`, operation))
}

func (b *Bench) strings(query string, args ...any) []string {
	b.t.Helper()
	rows, err := b.plain.QueryContext(context.Background(), query, args...)
	testutil.FailErr(b.t, "read bench", err)
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var s string
		testutil.FailErr(b.t, "scan bench", rows.Scan(&s))
		out = append(out, s)
	}
	testutil.FailErr(b.t, "read bench", rows.Err())
	return out
}

// Mint returns a new ID each time and never the same one twice.
func (b *Bench) Mint(context.Context, string, string) (any, error) {
	return fmt.Sprintf("id-%d", b.minted.Add(1)), nil
}

// Readers serve what the services applied.
func (b *Bench) Readers() *recordrelations.Readers {
	return &recordrelations.Readers{
		SharedFindings: func(ctx context.Context, req recordrelations.Request) ([]recordrelations.SharedFindingsRow, []recordrelations.Incomplete, error) {
			id, _ := req.Equal["finding_id"].(string)
			rows, err := b.plain.QueryContext(ctx, `SELECT finding_id, summary, body, ref FROM bench_findings WHERE ?1 = '' OR finding_id = ?1 ORDER BY rowid`, id)
			if err != nil {
				return nil, nil, err
			}
			defer func() { _ = rows.Close() }()
			var out []recordrelations.SharedFindingsRow
			for rows.Next() {
				r := recordrelations.SharedFindingsRow{Seq: int64(len(out) + 1), CreatedAt: "2026-12-22T00:00:00Z", RowUntrusted: b.Untrusted}
				if err := rows.Scan(&r.FindingId, &r.Summary, &r.Body, &r.Ref); err != nil {
					return nil, nil, err
				}
				out = append(out, r)
			}
			return out, nil, rows.Err()
		},
		HostResources: func(context.Context, recordrelations.Request) ([]recordrelations.HostResourcesRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		},
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{{MessageId: "m-1", Ord: 1, Role: api.MessageRoleUser, CreatedAt: "2026-12-22T00:00:00Z", SourceSeq: 1, Body: "a message"}}, nil, nil
		},
	}
}

// Relations is the catalog with the two relations the services settle declared
// writable by the session that reads them. A caller may edit the declarations.
func Relations(edit ...func(map[recordrelations.Name]*recordrelations.WriteSpec)) []recordrelations.Relation {
	const host, agent = recordrelations.ColumnHost, recordrelations.ColumnAgent
	owner := []recordrelations.WriteOwnerRule{{Role: recordrelations.OwnerSelfSession}}
	unjudged := recordrelations.RowApproval{Unjudged: "the bench judges no row"}
	specs := map[recordrelations.Name]*recordrelations.WriteSpec{
		recordrelations.SharedFindings: {
			OwnRows: true,
			Columns: map[string]recordrelations.WriteColumnSpec{
				"finding_id": {Authority: host}, "seq": {Authority: host}, "agent": {Authority: host},
				"summary": {Authority: agent}, "body": {Authority: agent}, "ref": {Authority: agent}, "created_at": {Authority: host},
			},
			Operations: []recordrelations.WriteOperation{{
				ID: "shared_findings.insert", Owner: owner, Approval: unjudged,
				Forms:   []recordrelations.WriteFormSpec{{Kind: recordrelations.WriteFormInsert}, {Kind: recordrelations.WriteFormInsertSelect}},
				Settles: recordrelations.SettleCommit, Effect: recordrelations.EffectHostState, Service: Findings,
				StableKey: []string{"finding_id"}, IDColumn: "finding_id", PermanentRows: true,
				Defaults: map[string]any{"seq": int64(0), "ref": "", "created_at": ""},
			}},
		},
		recordrelations.HostResources: {
			OwnRows: true,
			Columns: map[string]recordrelations.WriteColumnSpec{"id": {Authority: host}, "name": {Authority: agent}, "kind": {Authority: agent}},
			Operations: []recordrelations.WriteOperation{{
				ID: "host_resources.insert", Owner: owner, Approval: unjudged,
				Forms:   []recordrelations.WriteFormSpec{{Kind: recordrelations.WriteFormInsert}},
				Settles: recordrelations.SettleInvocationEnd, Effect: recordrelations.EffectHostState, Service: Resources,
				StableKey: []string{"id"}, IDColumn: "id", PermanentRows: true,
				Defaults: map[string]any{"kind": "deferred", "status": "pending", "host_support": "supported", "connection_mode": "local", "access_policy": "open"},
			}},
		},
	}
	for _, e := range edit {
		e(specs)
	}
	relations := recordrelations.All()
	for i := range relations {
		relations[i].Write = specs[relations[i].Name]
	}
	return relations
}

// Operations are the writes of Relations, and the shared resource that a test
// adds beside them.
func Operations() []string {
	return []string{"shared_findings.insert", "host_resources.insert", "host_resources.share"}
}

// Reach reads every kind and has the Operations.
func Reach(session string) *recordrelations.Reach {
	granted := map[string]bool{}
	for _, op := range Operations() {
		granted[op] = true
	}
	return &recordrelations.Reach{
		Kinds:           recordrelations.AllKinds(),
		WriteOperations: granted,
		Topology:        recordrelations.Topology{SessionID: session},
	}
}

// Never is a timer that does not expire.
func Never(time.Duration) (<-chan time.Time, func()) { return nil, func() {} }

// Expired is a timer that already has.
func Expired(time.Duration) (<-chan time.Time, func()) {
	c := make(chan time.Time, 1)
	c <- time.Time{}
	return c, func() {}
}

// Admit admits every commit and prepares its rows by these.
func Admit(preparers map[string]recordcommits.Preparer) recordcommits.Admission {
	return recordcommits.Admission{Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
		return preparers, nil
	}}
}
