package coordinationrecords

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type f25StaticSource struct{}

func (f25StaticSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{
		ID:            "snap-f25",
		ContentDigest: "digest-f25",
		Tables: map[string][][]any{
			"snapshot": {{int64(relation.SchemaVersion), "snap-f25", "root", nil, int64(0)}},
			"coverage": {},
		},
	}, nil
}

type f25Budget struct{}

func (f25Budget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

type f25Broker struct {
	rootPath string
	readers  *recordrelations.Readers
	newDB    bool
}

func (b *f25Broker) Open(_ context.Context, operand string, readonly bool) (*shell.Lease, error) {
	if operand == "records.db" {
		return &shell.Lease{
			RootID:        "rec-f25",
			ReadOnly:      true,
			New:           true,
			Memory:        true,
			Records:       true,
			RecordReaders: b.readers,
			Validate:      func(context.Context) error { return nil },
			Authorize:     func(context.Context, string) error { return nil },
			Close:         func() error { return nil },
		}, nil
	}
	return &shell.Lease{
		RootID:        "root-f25",
		Path:          b.rootPath,
		ReadOnly:      readonly,
		New:           b.newDB,
		Source:        f25StaticSource{},
		RecordReaders: b.readers,
		Acquire:       func(context.Context) (func(), error) { return func() {}, nil },
		Publish:       func(_ context.Context, _ int64, commit func() error) error { return commit() },
		Initialized: func(context.Context) error {
			b.newDB = false
			return nil
		},
		Validate:  func(context.Context) error { return nil },
		Authorize: func(context.Context, string) error { return nil },
		Close:     func() error { return nil },
	}, nil
}

func (b *f25Broker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

func (b *f25Broker) Publish(_ context.Context, _ []string, fn func() error) error { return fn() }

// findingsWriterFixture stages findings on a writer whose settlement is a real
// findings store, and counts them on a second connection.
type findingsWriterFixture struct {
	broker    *f25Broker
	writer    *shell.Reader
	peer      *shell.Reader
	copyState *shell.CopyState
}

func newFindingsWriterFixture(t *testing.T) *findingsWriterFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "findings-writer.db")
	testdbseed.InsertSession(t, sqlDB, "sess-f25", testdbseed.DefaultProjectID)
	store := findings.NewSQLStore(sqlDB)
	store.SetEventOutbox(eventoutbox.New(sqlDB, events.NewMemoryHub()))

	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{{
				MessageId: "m-1", Ord: 1, Role: "user", CreatedAt: "2026-12-22T00:00:00Z", SourceSeq: 1, Body: "private transcript", RowUntrusted: true,
			}}, nil, nil
		},
	}
	Bind(readers, Deps{RootSessionID: "sess-f25", Findings: store})
	f := &findingsWriterFixture{
		broker:    &f25Broker{rootPath: filepath.Join(t.TempDir(), "root.db"), readers: readers, newDB: true},
		copyState: shell.NewCopyState(),
	}
	f.peer = f.openRecords(t, nil)

	settlement := NewFindingsSettlement(FindingsSettlementConfig{
		ReceiptID:     "rcpt-f25",
		ProjectID:     testdbseed.DefaultProjectID,
		RootSessionID: "sess-f25",
		WorkerID:      "worker-a",
		Mode:          GroundingBlock,
		ObservedRef:   func(_ context.Context, ref string) bool { return ref == "src/seen.go" },
		AuditFinding:  func(context.Context, string, string) error { return nil },
		Applier:       store,
	})
	writer, err := shell.OpenSession(t.Context(), shell.Invocation{
		Args:             []string{"root.db"},
		Broker:           f.broker,
		Budget:           f25Budget{},
		OperationID:      "op-f25",
		CopyState:        f.copyState,
		AdmitWrite:       func(context.Context, shell.Write) error { return nil },
		ValidateRequests: settlement.Validate,
		ApplyRequests:    settlement.Apply,
	}, false)
	if err != nil {
		t.Fatalf("open writer conn: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	f.writer = writer
	return f
}

func (f *findingsWriterFixture) openRecords(t *testing.T, copyState *shell.CopyState) *shell.Reader {
	t.Helper()
	conn, err := shell.OpenReader(t.Context(), shell.Invocation{
		Args:      []string{"records.db"},
		Broker:    f.broker,
		Budget:    f25Budget{},
		CopyState: copyState,
	})
	if err != nil {
		t.Fatalf("open records conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (f *findingsWriterFixture) exec(t *testing.T, sql string) {
	t.Helper()
	if _, err := f.writer.Execute(sql, shell.Parameters{}); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (f *findingsWriterFixture) stage(summary, ref string) error {
	return f.writer.StageHostRequest(shell.HostRequest{
		Table:   "shared_findings",
		Columns: []string{"summary", "ref"},
		Payload: map[string]any{"summary": summary, "ref": ref},
	})
}

func (f *findingsWriterFixture) mustStage(t *testing.T, summary, ref string) {
	t.Helper()
	if err := f.stage(summary, ref); err != nil {
		t.Fatalf("stage %q: %v", summary, err)
	}
}

func (f *findingsWriterFixture) commitOne(t *testing.T) {
	t.Helper()
	f.exec(t, "BEGIN")
	f.mustStage(t, "committed finding", "src/seen.go")
	f.exec(t, "COMMIT")
	f.requirePeerCount(t, 1, "after COMMIT")
}

func (f *findingsWriterFixture) requirePeerCount(t *testing.T, want int64, when string) {
	t.Helper()
	cur, err := f.peer.Execute("SELECT count(*) FROM shared_findings", shell.Parameters{})
	if err != nil {
		t.Fatalf("peer query: %v", err)
	}
	defer func() { _ = cur.Close() }()
	row, err := cur.Next()
	if err != nil || len(row) != 1 {
		t.Fatalf("peer fetch: row=%v err=%v", row, err)
	}
	if got, ok := row[0].(int64); !ok || got != want {
		t.Fatalf("peer saw %v findings %s, want %d", row[0], when, want)
	}
}

func TestSharedFindingsReachPeersOnlyAtCommit(t *testing.T) {
	f := newFindingsWriterFixture(t)
	f.exec(t, "BEGIN")
	f.mustStage(t, "committed finding", "src/seen.go")
	f.exec(t, "SAVEPOINT s1")
	f.mustStage(t, "rolled back savepoint", "src/seen.go")
	f.exec(t, "ROLLBACK TO s1")
	f.requirePeerCount(t, 0, "before COMMIT")
	f.exec(t, "COMMIT")
	f.requirePeerCount(t, 1, "after COMMIT")
}

func TestSharedFindingsAreDiscardedByRollback(t *testing.T) {
	f := newFindingsWriterFixture(t)
	f.commitOne(t)
	f.exec(t, "BEGIN")
	f.mustStage(t, "rolled back tx", "src/seen.go")
	f.exec(t, "ROLLBACK")
	f.requirePeerCount(t, 1, "after ROLLBACK")
}

func TestOneUngroundedFindingRefusesTheWholeCommit(t *testing.T) {
	f := newFindingsWriterFixture(t)
	f.commitOne(t)
	f.exec(t, "BEGIN")
	f.mustStage(t, "valid earlier row", "src/seen.go")
	f.mustStage(t, "unobserved row", "src/unseen.go")
	_, err := f.writer.Execute("COMMIT", shell.Parameters{})
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.FindingUngrounded {
		t.Fatalf("COMMIT with unobserved ref: err=%v, want FINDING_UNGROUNDED", err)
	}
	_, _ = f.writer.Execute("ROLLBACK", shell.Parameters{})
	f.requirePeerCount(t, 1, "after refused commit")
}

func TestSharedFindingsAreRefusedAfterReadingATranscript(t *testing.T) {
	f := newFindingsWriterFixture(t)
	f.commitOne(t)
	conn := f.openRecords(t, f.copyState)
	cur, err := conn.Execute("SELECT body FROM messages", shell.Parameters{})
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	_, _ = cur.Next()
	_ = cur.Close()
	_ = conn.Close()

	err = f.stage("leaked", "src/seen.go")
	if shell.Kind(err) != shell.RecordsCopyRefused {
		t.Fatalf("StageHostRequest after non-persistable read: kind=%q err=%v, want %q", shell.Kind(err), err, shell.RecordsCopyRefused)
	}
	f.requirePeerCount(t, 1, "after copy refusal")
}
