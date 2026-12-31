package sourceledger

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Read a real file on the transaction that the history query will use.
// This lets a writer commit between reads without changing the ledger.
type snapshotAfterHead struct {
	db.Handle
	after func(context.Context) error
}

func (s snapshotAfterHead) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := db.BeginReadSnapshot(ctx, s.Handle)
	if err != nil {
		return nil, err
	}
	_, err = db.New(tx).GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: "p1", BranchID: sourcebranch.Trunk.String(), RootID: "r1", Path: "a.txt",
	})
	if err == nil {
		err = s.after(ctx)
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func historyAfterHead(store *Store, after func(context.Context) error) *History {
	reader := *store.History
	reader.sqlDB = snapshotAfterHead{Handle: store.sqlDB, after: after}
	return &reader
}

func TestQueryRootEffectsReadSnapshotAllowsConcurrentWriteAndHidesIt(t *testing.T) {
	store, ctx := openLedger(t)
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		OperationID:    "op-1",
		ActorLabel:     "original-author",
		After:          []byte("line1\n"),
	})

	reader := historyAfterHead(store, func(ctx context.Context) error {
		err := store.Record(ctx, RecordInput{
			RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
			ProjectID:      "p1",
			Op:             api.SourceChangeOpWrite,
			Origin:         api.SourceChangeOriginAgent,
			SessionID:      "s-concurrent",
			OperationID:    "op-2",
			Before:         []byte("line1\n"),
			After:          []byte("line1\nline2\n"),
		})
		if err == nil {
			_, err = store.History.sqlDB.ExecContext(ctx, `UPDATE source_operations SET actor_label = 'mutated-after-snapshot' WHERE project_id = 'p1'`)
		}
		return err
	})

	snap, err := reader.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1",
		Branch:    sourcebranch.Trunk,
		RootID:    "r1",
	})
	testutil.FailErr(t, "QueryRootEffects", err)
	if len(snap.Effects) != 1 || snap.Effects[0].Op != api.SourceChangeOpCreate || snap.Effects[0].Origin != api.SourceChangeOriginUser {
		t.Fatalf("snapshot saw effects %+v, want only the initial user create", snap.Effects)
	}
	contributors := snap.Effects[0].Contributors
	if len(contributors) != 1 || contributors[0].Origin != api.SourceChangeOriginUser || contributors[0].ActorLabel != "original-author" {
		t.Fatalf("snapshot contributors = %+v, want the original user", contributors)
	}

	after, err := store.History.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1",
		Branch:    sourcebranch.Trunk,
		RootID:    "r1",
	})
	testutil.FailErr(t, "QueryRootEffects after concurrent write", err)
	if len(after.Effects) != 2 {
		t.Fatalf("post-write snapshot saw %d effects, want 2", len(after.Effects))
	}
	if snap.Ordinal < snap.Effects[0].Ordinal || snap.Ordinal >= after.Effects[1].Ordinal {
		t.Fatalf("snapshot revision %d does not separate effects %d and %d", snap.Ordinal, snap.Effects[0].Ordinal, after.Effects[1].Ordinal)
	}
	if len(after.Effects[0].Contributors) != 1 || after.Effects[0].Contributors[0].ActorLabel != "mutated-after-snapshot" {
		t.Fatalf("post-write snapshot contributors = %+v, want mutated-after-snapshot", after.Effects[0].Contributors)
	}
}

func TestAttributionReadSnapshotConsistentAcrossConcurrentWrite(t *testing.T) {
	for _, mode := range []string{"VersionAttribution", "QueryAttribution"} {
		t.Run(mode, func(t *testing.T) {
			store, ctx := openLedger(t)
			mustRecord(t, store, ctx, RecordInput{
				RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
				ProjectID:      "p1",
				Op:             api.SourceChangeOpCreate,
				Origin:         api.SourceChangeOriginUser,
				OperationID:    "op-v1",
				After:          []byte("alpha\n"),
			})
			v1Head, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
			testutil.FailErr(t, "resolve v1 head", err)
			v1VersionID := v1Head.VersionID

			reader := historyAfterHead(store, func(ctx context.Context) error {
				return store.Record(ctx, RecordInput{
					RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
					ProjectID:      "p1",
					Op:             api.SourceChangeOpWrite,
					Origin:         api.SourceChangeOriginAgent,
					SessionID:      "s-next",
					OperationID:    "op-v2",
					Before:         []byte("alpha\n"),
					After:          []byte("beta\n"),
				})
			})

			var (
				res   AttributionResult
				known bool
			)
			if mode == "VersionAttribution" {
				res, known, err = reader.VersionAttribution(ctx, "p1", v1VersionID)
				testutil.FailErr(t, "VersionAttribution", err)
				if !known {
					t.Fatal("VersionAttribution returned known=false while v1 was head in snapshot")
				}
			} else {
				res, err = reader.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
				testutil.FailErr(t, "QueryAttribution", err)
			}
			if res.VersionID != v1VersionID {
				t.Fatalf("%s returned version %q, want %q", mode, res.VersionID, v1VersionID)
			}
			if len(res.Intervals) == 0 {
				t.Fatalf("%s returned no intervals", mode)
			}
			for _, iv := range res.Intervals {
				if iv.Origin != api.SourceChangeOriginUser {
					t.Fatalf("%s mixed authors from later version: %+v", mode, res.Intervals)
				}
			}

			// After v2 is committed, VersionAttribution for v1 (without saved text state)
			// must report unknown rather than returning v2's authors.
			_, staleKnown, err := store.History.VersionAttribution(ctx, "p1", v1VersionID)
			testutil.FailErr(t, "stale VersionAttribution", err)
			if staleKnown {
				t.Fatal("VersionAttribution for superseded version without saved text state returned known=true")
			}
		})
	}
}

func TestVersionAttributionUnknownWhenSavedBytesUnavailable(t *testing.T) {
	store, ctx := seedSavedTextAttribution(t)
	v2Head, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "resolve v2 head", err)

	// Supersede v2 so v2 is no longer head, but its saved text state and blob still exist.
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpWrite,
		Origin:         api.SourceChangeOriginUser,
		OperationID:    "op-v3",
		Before:         []byte("alpha\ngamma\n"),
		After:          []byte("alpha\ngamma\ndelta\n"),
	})

	presentRes, presentKnown, err := store.History.VersionAttribution(ctx, "p1", v2Head.VersionID)
	testutil.FailErr(t, "VersionAttribution with present saved blob", err)
	if !presentKnown {
		t.Fatal("VersionAttribution returned known=false while saved version bytes were present")
	}
	assertSavedAgentLine(t, presentRes)

	// Remove the superseded version's content blob while keeping its text metadata.
	var objectPath string
	err = store.sqlDB.QueryRowContext(ctx,
		`SELECT object_path FROM source_file_versions WHERE id = ?`, v2Head.VersionID,
	).Scan(&objectPath)
	testutil.FailErr(t, "lookup v2 object_path", err)
	if objectPath == "" {
		t.Fatal("expected persisted object_path for v2")
	}
	testutil.FailErr(t, "remove v2 blob", store.Content.Remove(objectPath))

	_, missingKnown, err := store.History.VersionAttribution(ctx, "p1", v2Head.VersionID)
	testutil.FailErr(t, "VersionAttribution with missing saved blob", err)
	if missingKnown {
		t.Fatal("VersionAttribution returned known=true after saved version bytes became unavailable")
	}
}

func seedSavedTextAttribution(t *testing.T) (*Store, context.Context) {
	t.Helper()
	store, ctx := openLedger(t)
	location := RecordLocation{RootID: "r1", Path: "a.txt"}
	base := &TextState{DocumentID: "doc", Epoch: 1, Revision: 1, Spans: []TextSpan{{Index: 0, Length: 6, Client: 1}}}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginExternal, OperationID: "op-create",
		After: []byte("alpha\n"), TextAfter: base,
	})
	created, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "query created", err)

	tx, err := store.sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin contribution tx", err)
	testutil.FailErr(t, "record text contribution", RecordTextContributionTx(ctx, tx, TextContribution{
		ProjectID: "p1", FileID: created.FileID, DocumentID: "doc", Epoch: 1, Revision: 2,
		OperationID: "op-edit", Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		ToolCallID: "call-1", ToolName: "edit", Inserted: []TextIdentityRange{{Client: 2, End: 6}},
		CreatedAt: time.Now().UTC(),
	}))
	testutil.FailErr(t, "commit contribution tx", tx.Commit())

	edited := &TextState{DocumentID: "doc", Epoch: 1, Revision: 2, Spans: []TextSpan{{Index: 0, Length: 6, Client: 1}, {Index: 6, Length: 6, Client: 2}}}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1",
		OperationID: "op-edit", Before: []byte("alpha\n"), After: []byte("alpha\ngamma\n"),
		TextBefore: base, TextAfter: edited,
	})
	return store, ctx
}

func assertSavedAgentLine(t *testing.T, res AttributionResult) {
	t.Helper()
	for _, iv := range res.Intervals {
		if iv.Origin == api.SourceChangeOriginAgent && iv.StartLine == 2 {
			return
		}
	}
	t.Fatalf("missing agent attribution on line 2: %+v", res.Intervals)
}

func readerPoolSize(t *testing.T, store *Store) int {
	t.Helper()
	database, ok := store.sqlDB.(*db.Store)
	if !ok {
		t.Fatalf("expected a pooled ledger fixture, got %T", store.sqlDB)
	}
	size := database.Stats().Reader.MaxOpenConnections
	if size <= 0 {
		t.Fatalf("expected a bounded reader pool, got %d", size)
	}
	return size
}

func holdAllButOneReader(t *testing.T, ctx context.Context, store *Store) {
	t.Helper()
	for range readerPoolSize(t, store) - 1 {
		tx, err := db.BeginReadSnapshot(ctx, store.sqlDB)
		testutil.FailErr(t, "hold reader snapshot", err)
		t.Cleanup(func() { _ = tx.Rollback() })
	}
}

func TestQueryAttributionSavedTextNeverDeadlocksReaderPool(t *testing.T) {
	store, _ := seedSavedTextAttribution(t)
	poolSize := readerPoolSize(t, store)
	callers := poolSize + max(1, poolSize/2)

	var arrived atomic.Int64
	release := make(chan struct{})
	reader := historyAfterHead(store, func(ctx context.Context) error {
		if arrived.Add(1) == int64(poolSize) {
			close(release)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	callCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	type result struct {
		attribution AttributionResult
		err         error
	}
	results := make(chan result, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			res, err := reader.QueryAttribution(callCtx, "p1", sourcebranch.Trunk, "r1", "a.txt")
			results <- result{res, err}
		})
	}
	wg.Wait()
	close(results)
	for res := range results {
		testutil.FailErr(t, "concurrent QueryAttribution with saved text", res.err)
		assertSavedAgentLine(t, res.attribution)
	}
	if got := arrived.Load(); got != int64(callers) {
		t.Fatalf("opened %d read transactions, want %d", got, callers)
	}
}

func TestQueryAttributionSavedTextWithSingleFreeConnection(t *testing.T) {
	store, _ := seedSavedTextAttribution(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	holdAllButOneReader(t, ctx, store)
	res, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "QueryAttribution with single free reader connection", err)
	assertSavedAgentLine(t, res)
}

func TestReadViewConsistentSnapshotAndSingleConnection(t *testing.T) {
	store, ctx := openLedger(t)
	testutil.FailErr(t, "seed two files", store.RecordBatch(ctx, []RecordInput{
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1",
			Op:             api.SourceChangeOpCreate,
			Origin:         api.SourceChangeOriginUser,
			OperationID:    "op-seed",
			After:          []byte("a1\n"),
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "b.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1",
			Op:             api.SourceChangeOpCreate,
			Origin:         api.SourceChangeOriginUser,
			OperationID:    "op-seed",
			After:          []byte("b1\n"),
		},
	}))

	// Seed a git transition before opening the ReadView.
	_, err := store.sqlDB.ExecContext(ctx, `INSERT INTO source_git_transitions
		(id, project_id, root_id, kind, ordinal, observed_ts)
		VALUES ('tr-before', 'p1', 'r1', 'checkout', 1, '2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed pre-view git transition", err)

	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	holdAllButOneReader(t, callCtx, store)
	rv, err := store.History.OpenReadView(callCtx)
	testutil.FailErr(t, "OpenReadView", err)
	defer func() { _ = rv.Close() }()

	// Nested OpenReadView reuses the same snapshot without taking a second connection.
	nested, err := rv.History.OpenReadView(callCtx)
	testutil.FailErr(t, "nested OpenReadView", err)
	testutil.FailErr(t, "close nested ReadView", nested.Close())

	paths, err := rv.History.PresentFiles(callCtx, "p1", sourcebranch.Trunk, "r1")
	testutil.FailErr(t, "PresentFiles in ReadView", err)
	if len(paths) != 2 {
		t.Fatalf("PresentFiles = %v, want 2 files", paths)
	}

	// Commit a two-file update while the ReadView is open.
	testutil.FailErr(t, "concurrent two-file write", store.RecordBatch(callCtx, []RecordInput{
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1",
			Op:             api.SourceChangeOpWrite,
			Origin:         api.SourceChangeOriginAgent,
			SessionID:      "s-next",
			OperationID:    "op-update",
			Before:         []byte("a1\n"),
			After:          []byte("a1\na2\n"),
		},
		{
			RecordLocation: RecordLocation{RootID: "r1", Path: "b.txt", EntryKind: EntryKindFile},
			ProjectID:      "p1",
			Op:             api.SourceChangeOpWrite,
			Origin:         api.SourceChangeOriginAgent,
			SessionID:      "s-next",
			OperationID:    "op-update",
			Before:         []byte("b1\n"),
			After:          []byte("b1\nb2\n"),
		},
	}))

	// Commit a second git transition while the ReadView is open.
	_, err = store.sqlDB.ExecContext(ctx, `INSERT INTO source_git_transitions
		(id, project_id, root_id, kind, ordinal, observed_ts)
		VALUES ('tr-after', 'p1', 'r1', 'checkout', 2, '2026-01-01T00:01:00Z')`)
	testutil.FailErr(t, "seed post-view git transition", err)

	// Every read inside the open view must still observe only the pre-write state.
	for _, rel := range []string{"a.txt", "b.txt"} {
		attr, err := rv.History.QueryAttribution(callCtx, "p1", sourcebranch.Trunk, "r1", rel)
		testutil.FailErr(t, "QueryAttribution "+rel, err)
		if len(attr.Intervals) != 1 || attr.Intervals[0].Origin != api.SourceChangeOriginUser {
			t.Fatalf("%s attribution inside ReadView = %+v, want single user interval", rel, attr.Intervals)
		}
		head, err := rv.History.ResolveHead(callCtx, "p1", sourcebranch.Trunk, "r1", rel)
		testutil.FailErr(t, "ResolveHead "+rel, err)
		vis, err := rv.History.IsVersionVisibleOnBranch(callCtx, "p1", sourcebranch.Trunk, "r1", rel, head.VersionID, "", "", nil)
		testutil.FailErr(t, "IsVersionVisibleOnBranch "+rel, err)
		if !vis {
			t.Fatalf("%s version %s not visible in ReadView", rel, head.VersionID)
		}
		cmp, err := rv.Comparisons.CompareVersionPair(callCtx, "p1", "", head.VersionID)
		testutil.FailErr(t, "CompareVersionPair "+rel, err)
		if cmp.After.Content != rel[:1]+"1\n" {
			t.Fatalf("%s content in ReadView = %q, want %q", rel, cmp.After.Content, rel[:1]+"1\n")
		}
	}
	snap, err := rv.History.QueryRootEffects(callCtx, RootEffectsQuery{ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r1"})
	testutil.FailErr(t, "QueryRootEffects in ReadView", err)
	if len(snap.Effects) != 2 {
		t.Fatalf("QueryRootEffects in ReadView = %d effects, want 2", len(snap.Effects))
	}
	gitTrs, err := rv.Git.GitTransitionsByIDs(callCtx, []string{"tr-before", "tr-after"})
	testutil.FailErr(t, "GitTransitionsByIDs in ReadView", err)
	if _, ok := gitTrs["tr-before"]; !ok {
		t.Fatalf("ReadView missing pre-view git transition: %+v", gitTrs)
	}
	if _, leaked := gitTrs["tr-after"]; leaked {
		t.Fatalf("ReadView leaked post-view git transition: %+v", gitTrs)
	}

	testutil.FailErr(t, "close ReadView", rv.Close())
	testutil.FailErr(t, "idempotent second Close", rv.Close())

	// A new ReadView sees the updated state for both files and both git transitions.
	rv2, err := store.History.OpenReadView(callCtx)
	testutil.FailErr(t, "OpenReadView after write", err)
	defer func() { _ = rv2.Close() }()
	snap2, err := rv2.History.QueryRootEffects(callCtx, RootEffectsQuery{ProjectID: "p1", Branch: sourcebranch.Trunk, RootID: "r1"})
	testutil.FailErr(t, "QueryRootEffects in second ReadView", err)
	if len(snap2.Effects) != 4 {
		t.Fatalf("QueryRootEffects after close = %d effects, want 4", len(snap2.Effects))
	}
	gitTrs2, err := rv2.Git.GitTransitionsByIDs(callCtx, []string{"tr-before", "tr-after"})
	testutil.FailErr(t, "GitTransitionsByIDs in second ReadView", err)
	if len(gitTrs2) != 2 {
		t.Fatalf("second ReadView git transitions = %+v, want both tr-before and tr-after", gitTrs2)
	}
}

func TestReadViewSupportsQueryFileVersionsAndReviewPathHistory(t *testing.T) {
	store, ctx := openLedger(t)
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		OperationID:    "op-rv-1",
		ActorLabel:     "user-v1",
		After:          []byte("v1\n"),
	})
	fileID, _ := mustResolve(t, store, ctx, "a.txt")

	rv, err := store.History.OpenReadView(ctx)
	testutil.FailErr(t, "OpenReadView", err)
	defer func() { _ = rv.Close() }()

	// SQLite takes the snapshot of a read transaction at its first read.
	opened, err := rv.History.QueryFileVersions(ctx, "p1", fileID, 0, 10)
	testutil.FailErr(t, "first QueryFileVersions on ReadView", err)
	if len(opened.Versions) != 1 {
		t.Fatalf("versions before the concurrent write = %+v, want only v1", opened.Versions)
	}

	// Concurrent write after the ReadView took its snapshot.
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpWrite,
		Origin:         api.SourceChangeOriginAgent,
		SessionID:      "sess-concurrent",
		OperationID:    "op-rv-2",
		Before:         []byte("v1\n"),
		After:          []byte("v2\n"),
	})

	versions, err := rv.History.QueryFileVersions(ctx, "p1", fileID, 0, 10)
	testutil.FailErr(t, "QueryFileVersions on ReadView", err)
	if len(versions.Versions) != 1 || versions.Versions[0].ActorLabel != "user-v1" {
		t.Fatalf("ReadView QueryFileVersions = %+v, want only v1", versions.Versions)
	}

	review, err := rv.History.ReviewPathHistory(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt", false)
	testutil.FailErr(t, "ReviewPathHistory on ReadView", err)
	if review.FileID != fileID || len(review.Effects) != 1 {
		t.Fatalf("ReadView ReviewPathHistory = %+v, want fileID %s with 1 effect", review, fileID)
	}
}
