package shell_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Reach is decided by the values a program binds, each time it runs a statement.
func TestRecordsReachFollowsBoundValues(t *testing.T) {
	allObs := []recordrelations.ObservationsRow{
		{HandleId: "h-own", SessionId: "sess-w1", WorkerId: strPtr("w1"), LegId: strPtr("leg-1"), Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: new("2026-12-20T00:00:00Z")},
		{HandleId: "h-other", SessionId: "sess-w2", WorkerId: strPtr("w2"), LegId: strPtr("leg-2"), Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: new("2026-12-20T00:00:01Z")},
	}
	readers := &recordrelations.Readers{
		Observations: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			if sid, ok := req.Equal["session_id"].(string); ok {
				var out []recordrelations.ObservationsRow
				for _, r := range allObs {
					if r.SessionId == sid {
						out = append(out, r)
					}
				}
				return out, nil, nil
			}
			return allObs, nil, nil
		},
	}
	workerReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID: "sess-w1",
			LegID:     "leg-1",
			WorkerID:  "w1",
			IsWorker:  true,
		},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, workerReach),
	}}
	rdr, err := shell.OpenReader(t.Context(), shell.Invocation{Args: []string{"records.db"}, Broker: broker, Budget: unlimitedBudget{}})
	testutil.FailErr(t, "open reader", err)
	defer func() { testutil.FailErr(t, "close reader", rdr.Close()) }()

	read := func(sql string, named map[string]any) ([]any, error) {
		cur, err := rdr.Execute(sql, shell.Parameters{Named: named})
		if err != nil {
			return nil, err
		}
		row, err := cur.Next()
		return row, errors.Join(err, cur.Close())
	}
	const bySession, byScope = "SELECT handle_id FROM observations WHERE session_id = :sid", "SELECT handle_id FROM observations WHERE scope = :sc"
	for _, tc := range []struct {
		name, sql string
		named     map[string]any
		want      []any
	}{
		{"own leg", bySession, map[string]any{"sid": "sess-w1"}, []any{"h-own"}},
		{"another leg", bySession, map[string]any{"sid": "sess-w2"}, nil},
		{"session scope", byScope, map[string]any{"sc": "session"}, []any{"h-own"}},
	} {
		row, err := read(tc.sql, tc.named)
		testutil.FailErr(t, tc.name, err)
		if !slices.Equal(row, tc.want) {
			t.Errorf("%s: row = %v, want %v", tc.name, row, tc.want)
		}
	}
	if _, err := read(byScope, map[string]any{"sc": "project"}); shell.Kind(err) != shell.RecordsNotAvailable {
		t.Errorf("project scope for a worker: err %v (kind %q), want RecordsNotAvailable", err, shell.Kind(err))
	}
}

// TestRecordsCountStarRecordsNonPersistableRead verifies that an unqualified
// aggregate over a non-persistable relation on records.db records the read in
// the invocation CopyState.
func TestRecordsCountStarRecordsNonPersistableRead(t *testing.T) {
	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{{MessageId: "m1", Ord: 1, Role: "user", CreatedAt: "2026-12-20T00:00:00Z", Body: "hello"}}, nil, nil
		},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, &recordrelations.Reach{Kinds: recordrelations.AllKinds()}),
	}}
	cs := shell.NewCopyState()
	rdr, err := shell.OpenReader(t.Context(), shell.Invocation{Args: []string{"records.db"}, Broker: broker, Budget: unlimitedBudget{}, CopyState: cs})
	testutil.FailErr(t, "open reader", err)
	defer func() { testutil.FailErr(t, "close reader", rdr.Close()) }()

	cur, err := rdr.Execute("SELECT count(*) FROM messages", shell.Parameters{})
	testutil.FailErr(t, "execute count(*)", err)
	row, err := cur.Next()
	testutil.FailErr(t, "fetch count(*)", err)
	if len(row) != 1 || row[0] != int64(1) {
		t.Fatalf("count(*) row = %v, want [1]", row)
	}
	testutil.FailErr(t, "close cursor", cur.Close())

	wantCopyRefused(t, cs)
}

// wantCopyRefused wants the invocation to refuse a save because it read messages.
func wantCopyRefused(t *testing.T, cs *shell.CopyState) {
	t.Helper()
	var refused *shell.CopyRefusedError
	if err := cs.CheckWrite("notes", nil); !errors.As(err, &refused) || !slices.Contains(refused.Relations, "messages") {
		t.Fatalf("save after reading messages = %v, want a refusal that names them", err)
	}
}

// TestRecordsOmittedSchemaAuthReadRespectsDatabaseKind verifies that omitted-
// schema AuthRead (such as count(*) and EXISTS) maps records-database relations
// only to records aliases and root-database relations only to root aliases,
// including when both are attached and when one kind is withheld.
func TestRecordsOmittedSchemaAuthReadRespectsDatabaseKind(t *testing.T) {
	recReaders := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{{MessageId: "m1", Ord: 1, Role: "user", CreatedAt: "2026-12-20T00:00:00Z", Body: "hello"}}, nil, nil
		},
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationsRow{{HandleId: "h1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", CreatedAt: new("2026-12-20T00:00:00Z")}}, nil, nil
		},
	}
	rootReaders := &recordrelations.Readers{
		GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.GitCommitsRow{{Sha: "abc123", AuthorTime: "2026-12-20T00:00:00Z", CommitTime: "2026-12-20T00:00:00Z", Subject: "init", ParentCount: 0}}, nil, nil
		},
	}
	// Hold session + root, withhold sandbox.
	reach := &recordrelations.Reach{
		Kinds: map[recordrelations.Kind]bool{
			recordrelations.SessionKind: true,
			recordrelations.RootKind:    true,
		},
		Topology: recordrelations.Topology{SessionID: "s1"},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", recReaders, reach),
		"root.db":    newRootLease("root-1", staticSource{}, rootReaders, reach),
	}}
	cs := shell.NewCopyState()
	rdr, err := shell.OpenReader(t.Context(), shell.Invocation{Args: []string{"records.db"}, Broker: broker, Budget: unlimitedBudget{}, CopyState: cs})
	testutil.FailErr(t, "open reader", err)
	defer func() { testutil.FailErr(t, "close reader", rdr.Close()) }()

	att, err := rdr.Execute("ATTACH DATABASE ? AS app", shell.Parameters{Positional: []any{"root.db"}})
	testutil.FailErr(t, "attach root", err)
	testutil.FailErr(t, "close attach", att.Close())

	for _, tc := range []struct {
		sql  string
		want int64
	}{
		{"SELECT count(*) FROM observations", 1},
		{"SELECT EXISTS(SELECT 1 FROM messages)", 1},
		{"SELECT count(*) FROM app.git_commits", 1},
		{"SELECT EXISTS(SELECT 1 FROM app.git_commits)", 1},
	} {
		cur, err := rdr.Execute(tc.sql, shell.Parameters{})
		testutil.FailErr(t, tc.sql, err)
		row, err := cur.Next()
		testutil.FailErr(t, "fetch "+tc.sql, err)
		if len(row) != 1 || row[0] != tc.want {
			t.Fatalf("%s: got %v, want [%d]", tc.sql, row, tc.want)
		}
		testutil.FailErr(t, "close "+tc.sql, cur.Close())
	}
	wantCopyRefused(t, cs)

	// Withheld sandbox relation under count(*) must still fail RecordsNotAvailable.
	deniedCur, err := rdr.Execute("SELECT count(*) FROM processes", shell.Parameters{})
	if err == nil {
		_ = deniedCur.Close()
	}
	if shell.Kind(err) != shell.RecordsNotAvailable {
		t.Fatalf("count(*) on withheld processes: kind=%q err=%v, want RecordsNotAvailable", shell.Kind(err), err)
	}
}

// Git relations refuse writes also where the database is writable.
func TestRecordsGitRelationsRemainReadOnlyInWritableDatabase(t *testing.T) {
	for _, sql := range []string{
		"DELETE FROM git_commits",
		"INSERT INTO git_refs(name, target, kind) VALUES ('heads/x', 'abc', 'branch')",
		"UPDATE git_status SET worktree_status = 'clean'",
		"DROP TABLE git_commit_files",
	} {
		lease := newRootLease("root-w", staticSource{}, &recordrelations.Readers{}, &recordrelations.Reach{Kinds: recordrelations.AllKinds()})
		lease.Path, lease.Memory, lease.ReadOnly = filepath.Join(t.TempDir(), "root.db"), false, false
		lease.Acquire = func(context.Context) (func(), error) { return func() {}, nil }
		lease.Publish = func(_ context.Context, _ int64, commit func() error) error { return commit() }
		lease.Initialized = func(context.Context) error { return nil }
		_, err := shell.Run(t.Context(), shell.Invocation{
			Args: []string{"root.db", sql}, Broker: &reachBrokerStub{leases: map[string]*shell.Lease{"root.db": lease}},
			Budget: unlimitedBudget{}, OperationID: "write", AdmitWrite: func(context.Context, shell.Write) error { return nil },
		})
		if shell.Kind(err) != shell.RecordsReadOnly {
			t.Errorf("%s: kind=%q err=%v, want RecordsReadOnly", sql, shell.Kind(err), err)
		}
	}
}
