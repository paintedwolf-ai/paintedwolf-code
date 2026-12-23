package shell_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestRecordsPreparedStatementRechecksReachOnRebind verifies that a statement
// prepared once on a Python/Reader connection re-evaluates topology and scope
// reach on every re-bind and step.
func TestRecordsPreparedStatementRechecksReachOnRebind(t *testing.T) {
	allObs := []recordrelations.ObservationsRow{
		{HandleId: "h-own", SessionId: "sess-w1", WorkerId: strPtr("w1"), LegId: strPtr("leg-1"), Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: "2026-12-20T00:00:00Z"},
		{HandleId: "h-other", SessionId: "sess-w2", WorkerId: strPtr("w2"), LegId: strPtr("leg-2"), Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: "2026-12-20T00:00:01Z"},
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

	stmt, err := rdr.Prepare("SELECT handle_id FROM observations WHERE session_id = :sid")
	testutil.FailErr(t, "prepare session_id query", err)

	curOwn, err := stmt.Execute(shell.Parameters{Named: map[string]any{"sid": "sess-w1"}})
	testutil.FailErr(t, "execute own leg", err)
	row, err := curOwn.Next()
	testutil.FailErr(t, "fetch own leg", err)
	if len(row) != 1 || row[0] != "h-own" {
		t.Fatalf("own leg row = %v, want [h-own]", row)
	}
	testutil.FailErr(t, "close own cursor", curOwn.Close())

	// Re-bind the same prepared statement to another leg: topology reach must
	// still withhold the other leg's row.
	curOther, err := stmt.Execute(shell.Parameters{Named: map[string]any{"sid": "sess-w2"}})
	testutil.FailErr(t, "execute other leg", err)
	leaked, err := curOther.Next()
	testutil.FailErr(t, "fetch other leg", err)
	if leaked != nil {
		t.Fatalf("re-bound prepared statement leaked another leg's row: %v", leaked)
	}
	testutil.FailErr(t, "close other cursor", curOther.Close())

	// Re-binding a prepared statement's hidden scope parameter from session to
	// project on a worker connection must be refused as RecordsNotAvailable.
	scopeStmt, err := rdr.Prepare("SELECT handle_id FROM observations WHERE scope = :sc")
	testutil.FailErr(t, "prepare scope query", err)

	curLocal, err := scopeStmt.Execute(shell.Parameters{Named: map[string]any{"sc": "session"}})
	testutil.FailErr(t, "execute session scope", err)
	localRow, err := curLocal.Next()
	testutil.FailErr(t, "fetch session scope", err)
	if len(localRow) != 1 || localRow[0] != "h-own" {
		t.Fatalf("session scope row = %v, want [h-own]", localRow)
	}
	testutil.FailErr(t, "close local cursor", curLocal.Close())

	curWide, err := scopeStmt.Execute(shell.Parameters{Named: map[string]any{"sc": "project"}})
	if err == nil {
		_, err = curWide.Next()
		_ = curWide.Close()
	}
	if shell.Kind(err) != shell.RecordsNotAvailable {
		t.Fatalf("re-bound worker widening err = %v (kind=%q), want RecordsNotAvailable", err, shell.Kind(err))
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

	if !cs.HasNonPersistable() {
		t.Fatal("CopyState did not record unqualified count(*) read of non-persistable messages")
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
			return []recordrelations.ObservationsRow{{HandleId: "h1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", CreatedAt: "2026-12-20T00:00:00Z"}}, nil, nil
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
	if !cs.HasNonPersistable() {
		t.Fatal("CopyState did not record EXISTS read of non-persistable messages")
	}

	// Withheld sandbox relation under count(*) must still fail RecordsNotAvailable.
	deniedCur, err := rdr.Execute("SELECT count(*) FROM processes", shell.Parameters{})
	if err == nil {
		_ = deniedCur.Close()
	}
	if shell.Kind(err) != shell.RecordsNotAvailable {
		t.Fatalf("count(*) on withheld processes: kind=%q err=%v, want RecordsNotAvailable", shell.Kind(err), err)
	}
}

// TestRecordsGitRelationsRemainReadOnlyInWritableSession verifies that Git
// relations reject writes with RecordsReadOnly even on a writable root session.
func TestRecordsGitRelationsRemainReadOnlyInWritableSession(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "root.db")
	writableLease := &shell.Lease{
		RootID:        "root-w",
		Path:          dbPath,
		New:           true,
		ReadOnly:      false,
		Source:        staticSource{},
		RecordReaders: &recordrelations.Readers{},
		Reach:         &recordrelations.Reach{Kinds: recordrelations.AllKinds()},
		Acquire:       func(context.Context) (func(), error) { return func() {}, nil },
		Publish:       func(_ context.Context, _ int64, commit func() error) error { return commit() },
		Initialized:   func(context.Context) error { return nil },
		Validate:      func(context.Context) error { return nil },
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{"root.db": writableLease}}
	sess, err := shell.OpenSession(t.Context(), shell.Invocation{
		Args:       []string{"root.db"},
		Broker:     broker,
		Budget:     unlimitedBudget{},
		AdmitWrite: func(context.Context, shell.Write) error { return nil },
	}, false)
	testutil.FailErr(t, "open writable session", err)
	defer func() { testutil.FailErr(t, "close writable session", sess.Close()) }()

	for _, sqlText := range []string{
		"DELETE FROM git_commits",
		"INSERT INTO git_refs(name, target, kind) VALUES ('heads/x', 'abc', 'branch')",
		"UPDATE git_status SET worktree_status = 'clean'",
		"DROP TABLE git_commit_files",
	} {
		cur, execErr := sess.Execute(sqlText, shell.Parameters{})
		if execErr == nil {
			_ = cur.Close()
		}
		if shell.Kind(execErr) != shell.RecordsReadOnly {
			t.Errorf("%s: kind=%q err=%v, want RecordsReadOnly", sqlText, shell.Kind(execErr), execErr)
		}
	}
}
