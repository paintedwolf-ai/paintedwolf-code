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

func TestQueryRootEffectsReadSnapshotAllowsConcurrentWriteAndHidesIt(t *testing.T) {
	store, ctx := openLedger(t)
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		OperationID:    "op-1",
		After:          []byte("line1\n"),
	})

	hookFired := false
	writeErrCh := make(chan error, 1)
	store.History.readSnapshotHook = func(stage string) {
		if stage != "after_revision" || hookFired {
			return
		}
		hookFired = true
		go func() {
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
			writeErrCh <- err
		}()
		if err := <-writeErrCh; err != nil {
			t.Errorf("concurrent write while QueryRootEffects open: %v", err)
		}
	}
	defer func() { store.History.readSnapshotHook = nil }()

	snap, err := store.History.QueryRootEffects(ctx, RootEffectsQuery{
		ProjectID: "p1",
		Branch:    sourcebranch.Trunk,
		RootID:    "r1",
	})
	testutil.FailErr(t, "QueryRootEffects", err)
	if !hookFired {
		t.Fatal("readSnapshotHook never fired")
	}
	if len(snap.Effects) != 1 || snap.Effects[0].Op != api.SourceChangeOpCreate || snap.Effects[0].Origin != api.SourceChangeOriginUser {
		t.Fatalf("snapshot saw effects %+v, want only the initial user create", snap.Effects)
	}
	for _, c := range snap.Effects[0].Contributors {
		if c.ActorLabel == "mutated-after-snapshot" {
			t.Fatalf("snapshot saw post-snapshot author mutation: %+v", snap.Effects[0].Contributors)
		}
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
	if len(after.Effects[0].Contributors) == 0 || after.Effects[0].Contributors[0].ActorLabel != "mutated-after-snapshot" {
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

			hookFired := false
			store.History.readSnapshotHook = func(stage string) {
				if stage != "after_head" || hookFired {
					return
				}
				hookFired = true
				done := make(chan error, 1)
				go func() {
					err := store.Record(context.Background(), RecordInput{
						RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
						ProjectID:      "p1",
						Op:             api.SourceChangeOpWrite,
						Origin:         api.SourceChangeOriginAgent,
						SessionID:      "s-next",
						OperationID:    "op-v2",
						Before:         []byte("alpha\n"),
						After:          []byte("beta\n"),
					})
					done <- err
				}()
				if err := <-done; err != nil {
					t.Errorf("concurrent write during %s: %v", mode, err)
				}
			}

			var (
				res   AttributionResult
				known bool
			)
			if mode == "VersionAttribution" {
				res, known, err = store.History.VersionAttribution(ctx, "p1", v1VersionID)
				testutil.FailErr(t, "VersionAttribution", err)
				if !known {
					t.Fatal("VersionAttribution returned known=false while v1 was head in snapshot")
				}
			} else {
				res, err = store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
				testutil.FailErr(t, "QueryAttribution", err)
			}
			store.History.readSnapshotHook = nil

			if !hookFired {
				t.Fatal("after_head hook never fired")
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

func TestQueryAttributionSavedTextNeverDeadlocksReaderPool(t *testing.T) {
	store, _ := seedSavedTextAttribution(t)
	const (
		poolSize = 8
		callers  = 12
	)

	var arrived atomic.Int32
	release := make(chan struct{})
	store.History.readSnapshotHook = func(stage string) {
		if stage != "after_head" {
			return
		}
		if arrived.Add(1) == poolSize {
			close(release)
		}
		<-release
	}
	defer func() { store.History.readSnapshotHook = nil }()

	callCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := store.History.QueryAttribution(callCtx, "p1", sourcebranch.Trunk, "r1", "a.txt")
			if err != nil {
				errs <- err
				return
			}
			assertSavedAgentLine(t, res)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent QueryAttribution with saved text failed: %v", err)
	}
}

func TestQueryAttributionSavedTextWithSingleFreeConnection(t *testing.T) {
	store, _ := seedSavedTextAttribution(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	const holdCount = 7 // readerOpenConns (8) - 1
	held := make([]*sql.Tx, 0, holdCount)
	defer func() {
		for _, tx := range held {
			_ = tx.Rollback()
		}
	}()
	for range holdCount {
		tx, err := db.BeginReadSnapshot(ctx, store.sqlDB)
		testutil.FailErr(t, "hold reader snapshot", err)
		held = append(held, tx)
	}

	res, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "QueryAttribution with single free reader connection", err)
	assertSavedAgentLine(t, res)
}
