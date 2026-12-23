package declindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

type stubWatchExtractor struct{}

func (stubWatchExtractor) ParserVersion() string { return "watch-v1" }

func (stubWatchExtractor) ExtractDeclarations(_ context.Context, _ string, _ []byte) DeclarationExtraction {
	return DeclarationExtraction{
		Supported: true,
		Declarations: []ExtractedDeclaration{
			{Name: "WatchSym", Kind: "function", Line: 1, Ordinal: 0},
		},
	}
}

func TestDeclWatchProofTransitionsLossReattachIncompleteAndFault(t *testing.T) {
	rootDir := t.TempDir()
	dbDir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("package a\n"), 0o644))

	mgr := NewManager(Host{
		DirPath: func() (string, error) { return dbDir, nil },
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

	var mu sync.Mutex
	curProof := WatchProof{
		BootID:         "boot-1",
		Epoch:          10,
		Opened:         1,
		PolicyIdentity: "policy-a",
		Valid:          true,
	}
	setProof := func(p WatchProof) {
		mu.Lock()
		curProof = p
		mu.Unlock()
	}
	watchState := func(context.Context) WatchProof {
		mu.Lock()
		defer mu.Unlock()
		return curProof
	}

	ctx := context.Background()
	makeQuery := func() Query {
		return Query{
			ProjectID:  "p-watch",
			RootID:     "r-watch",
			RootPath:   rootDir,
			Scope:      Scope{IncludeHidden: true},
			Prefix:     "Watch",
			Extractor:  stubWatchExtractor{},
			WatchState: watchState,
		}
	}

	// 1. Cold scan establishes watched snapshot under boot-1 / epoch 10 / opened 1 / policy-a.
	cold, err := mgr.Enumerate(ctx, "k-watch", makeQuery())
	testutil.FailErr(t, "cold enumerate", err)
	if cold.TreeWalks != 1 || cold.FilesScanned != 1 || len(cold.Rows) != 1 {
		t.Fatalf("cold = walks=%d scanned=%d rows=%d", cold.TreeWalks, cold.FilesScanned, len(cold.Rows))
	}

	warm, err := mgr.Enumerate(ctx, "k-watch", makeQuery())
	testutil.FailErr(t, "warm enumerate", err)
	if warm.TreeWalks != 0 || warm.FilesScanned != 0 {
		t.Fatalf("warm = walks=%d scanned=%d, want 0/0", warm.TreeWalks, warm.FilesScanned)
	}

	cases := []struct {
		name      string
		nextProof WatchProof
	}{
		{
			name:      "incomplete coverage or fault (Valid=false)",
			nextProof: WatchProof{},
		},
		{
			name: "watch loss and reattachment (Opened changed)",
			nextProof: WatchProof{
				BootID: "boot-1", Epoch: 10, Opened: 2, PolicyIdentity: "policy-a", Valid: true,
			},
		},
		{
			name: "BootID transition",
			nextProof: WatchProof{
				BootID: "boot-2", Epoch: 10, Opened: 2, PolicyIdentity: "policy-a", Valid: true,
			},
		},
		{
			name: "Epoch advance",
			nextProof: WatchProof{
				BootID: "boot-2", Epoch: 11, Opened: 2, PolicyIdentity: "policy-a", Valid: true,
			},
		},
		{
			name: "PolicyIdentity change",
			nextProof: WatchProof{
				BootID: "boot-2", Epoch: 11, Opened: 2, PolicyIdentity: "policy-b", Valid: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Ensure we start from a valid warm summary before transitioning.
			snap, warmOK, err := mgr.QueryWarmWithSummary(ctx, "k-watch", makeQuery(), false, false)
			testutil.FailErr(t, "pre-transition warm summary", err)
			if !warmOK {
				t.Fatal("expected warm summary before transition")
			}
			defer snap.Close()
			if !snap.Revalidate(ctx) {
				t.Fatal("expected Revalidate=true before transition")
			}

			// Apply the watch-state transition.
			setProof(tc.nextProof)

			if snap.Revalidate(ctx) {
				t.Fatalf("Revalidate returned true after %s", tc.name)
			}
			if snap2, ok2, wErr := mgr.QueryWarmWithSummary(ctx, "k-watch", makeQuery(), false, false); wErr != nil {
				testutil.FailErr(t, "post-transition warm summary", wErr)
			} else if ok2 {
				snap2.Close()
				t.Fatalf("QueryWarmWithSummary returned true after %s", tc.name)
			}

			// Enumerate must walk to re-verify under the new state.
			res, err := mgr.Enumerate(ctx, "k-watch", makeQuery())
			testutil.FailErr(t, "post-transition enumerate", err)
			if res.TreeWalks != 1 || res.FilesScanned != 0 {
				t.Fatalf("post-transition enumerate = walks=%d scanned=%d, want 1/0", res.TreeWalks, res.FilesScanned)
			}

			// If the new state is valid, the next call hits the warm fast path;
			// if invalid (incomplete/fault), restore valid proof for the next subtest.
			if tc.nextProof.Valid {
				rewarm, err := mgr.Enumerate(ctx, "k-watch", makeQuery())
				testutil.FailErr(t, "post-transition rewarm", err)
				if rewarm.TreeWalks != 0 || rewarm.FilesScanned != 0 {
					t.Fatalf("post-transition rewarm = walks=%d scanned=%d, want 0/0", rewarm.TreeWalks, rewarm.FilesScanned)
				}
			} else {
				stillCold, err := mgr.Enumerate(ctx, "k-watch", makeQuery())
				testutil.FailErr(t, "while invalid enumerate", err)
				if stillCold.TreeWalks != 1 {
					t.Fatalf("while invalid TreeWalks = %d, want 1", stillCold.TreeWalks)
				}
				setProof(WatchProof{
					BootID: "boot-1", Epoch: 10, Opened: 1, PolicyIdentity: "policy-a", Valid: true,
				})
				_, err = mgr.Enumerate(ctx, "k-watch", makeQuery())
				testutil.FailErr(t, "restore valid warm snapshot", err)
			}
		})
	}
}

// The row reservation runs inside the query, after the initial proof check.
// A transition there must invalidate the whole answer without a second charge.
func TestWatchedRowsExpireDuringCollection(t *testing.T) {
	for _, change := range []string{"coverage", "dirty", "detach"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			root, dir := t.TempDir(), t.TempDir()
			source := filepath.Join(root, "a.go")
			testutil.FailErr(t, "create source", os.WriteFile(source, []byte("package a\n"), 0o600))
			fenced := false
			mgr := NewManager(Host{
				DirPath:      func() (string, error) { return dir, nil },
				IsRootFenced: func(string, string) bool { return fenced },
			})
			t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })
			proof := WatchProof{Valid: true, BootID: "boot", Epoch: 1, Opened: 1, PolicyIdentity: "policy"}
			q := Query{ProjectID: "p", RootID: "r", RootPath: root, Prefix: "Watch", Extractor: stubWatchExtractor{}, WatchState: func(context.Context) WatchProof { return proof }}
			cold, err := mgr.Enumerate(ctx, "key", q)
			testutil.FailErr(t, "seed watch", err)
			if len(cold.Rows) != 1 {
				t.Fatalf("initial rows %v", cold.Rows)
			}
			var charged int64
			q.RowBudget = func(size int64) error {
				charged += size
				if charged == size {
					testutil.FailErr(t, "remove source", os.Remove(source))
					switch change {
					case "coverage":
						proof.Valid = false
					case "dirty":
						mgr.Invalidate(func(string) ([]string, bool) { return []string{"a.go"}, true })
					case "detach":
						fenced = true
					}
				}
				return nil
			}
			got, err := mgr.Enumerate(ctx, "key", q)
			if !errors.Is(err, pagedview.ErrExpired) || len(got.Rows) != 0 || charged != DeclarationRowBytes(cold.Rows[0]) {
				t.Fatalf("expired lookup rows=%v err=%v charge=%d", got.Rows, err, charged)
			}
			if !fenced {
				q.RowBudget = nil
				next, err := mgr.Enumerate(ctx, "key", q)
				testutil.FailErr(t, "rediscover after expiry", err)
				if next.Incomplete || len(next.Rows) != 0 || next.TreeWalks != 1 {
					t.Fatalf("rediscovery %+v", next)
				}
			}
		})
	}
}

// An edit reported between the last proof and the recorded coverage must not
// leave a warm answer behind, even though the watch proof itself still holds.
func TestInvalidationBeforeCoverageIsRecordedPreventsWarmAnswers(t *testing.T) {
	ctx := t.Context()
	root, dir := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "create source", os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o600))
	mgr := NewManager(Host{DirPath: func() (string, error) { return dir, nil }})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })
	proofs := 0
	q := Query{ProjectID: "p", RootID: "r", RootPath: root, Prefix: "Watch", Extractor: stubWatchExtractor{}, WatchState: func(context.Context) WatchProof {
		// A scan proves the watch before it starts and again after publishing.
		if proofs++; proofs == 2 {
			mgr.Invalidate(func(string) ([]string, bool) { return []string{"a.go"}, true })
		}
		return WatchProof{Valid: true, BootID: "boot", Epoch: 1, Opened: 1, PolicyIdentity: "policy"}
	}}
	first, err := mgr.Enumerate(ctx, "key", q)
	testutil.FailErr(t, "enumerate during invalidation", err)
	if first.Incomplete || len(first.Rows) != 1 || proofs != 2 {
		t.Fatalf("first answer %+v after %d proofs", first, proofs)
	}
	snap, warm, err := mgr.QueryWarmWithSummary(ctx, "key", q, false, false)
	testutil.FailErr(t, "warm summary after invalidation", err)
	if warm {
		snap.Close()
		t.Fatal("invalidated scan left a warm answer")
	}
	for _, want := range []int{1, 0} {
		next, err := mgr.Enumerate(ctx, "key", q)
		testutil.FailErr(t, "enumerate after invalidation", err)
		if next.TreeWalks != want || next.FilesScanned != want || len(next.Rows) != 1 {
			t.Fatalf("walks=%d scanned=%d rows=%d, want %d walks and scans and 1 row", next.TreeWalks, next.FilesScanned, len(next.Rows), want)
		}
	}
}

type countedCatalog struct {
	stubCleanIndex
	discoveries int
}

func (c *countedCatalog) DiscoverFiles(ctx context.Context, subtree string) ([]DiscoveredFile, error) {
	c.discoveries++
	return c.stubCleanIndex.DiscoverFiles(ctx, subtree)
}

// Human visibility and hidden visibility are independent dimensions. Neither
// scan below visits a hidden file that is only visible to a human.
func TestDeclarationScopeProofsCannotBeCombined(t *testing.T) {
	for _, source := range []string{"watch", "catalog"} {
		t.Run(source, func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			cat := &countedCatalog{stubCleanIndex: stubCleanIndex{instance: 1, revision: 1}}
			for _, name := range []string{"a.go", ".private.go"} {
				file := filepath.Join(root, name)
				testutil.FailErr(t, "seed", os.WriteFile(file, []byte("package p\n"), 0o600))
				info, err := os.Stat(file)
				testutil.FailErr(t, "stat", err)
				cat.files = append(cat.files, DiscoveredFile{Path: name, RevisionKey: CatalogMetaPrefix(info.Size(), info.ModTime()), CatalogMetaOnly: true, Size: info.Size()})
			}
			host := Host{
				DirPath:     func() (string, error) { return dir, nil },
				PathAllowed: func(rel string, s Scope) bool { return rel != ".private.go" || (s.HumanAudience && s.IncludeHidden) },
			}
			mgr := NewManager(host)
			t.Cleanup(func() { testutil.FailErr(t, "close", mgr.Drain(context.Background())) })
			q := Query{ProjectID: "p", RootID: "r", RootPath: root, Extractor: stubWatchExtractor{}, Prefix: "Watch"}
			if source == "catalog" {
				q.OpenCleanIndex = func(context.Context) (CleanIndex, bool) { return cat, true }
			} else {
				q.WatchState = func(context.Context) WatchProof {
					return WatchProof{Valid: true, BootID: "b", Epoch: 1, Opened: 1, PolicyIdentity: "p"}
				}
			}
			check := func(scope Scope, wantRows, wantDiscovery, wantScans int) {
				t.Helper()
				q.Scope = scope
				before := cat.discoveries
				res, err := mgr.Enumerate(t.Context(), "k", q)
				testutil.FailErr(t, "enumerate", err)
				discoveries := cat.discoveries - before + res.TreeWalks
				if res.Incomplete || len(res.Rows) != wantRows || discoveries != wantDiscovery || res.FilesScanned != wantScans {
					t.Fatalf("scope %+v discoveries=%d result=%+v", scope, discoveries, res)
				}
			}
			human := Scope{HumanAudience: true}
			hidden := Scope{IncludeHidden: true}
			both := Scope{HumanAudience: true, IncludeHidden: true}
			check(human, 1, 1, 1)
			check(hidden, 1, 1, 0)
			check(both, 2, 1, 1)
			check(human, 1, 0, 0)
			check(hidden, 1, 0, 0)
			testutil.FailErr(t, "drain", mgr.Drain(t.Context()))
			mgr = NewManager(host)
			// Instance and revision can repeat in a fresh process. Reuse stored
			// rows only after checking coverage against the newly opened root.
			check(both, 2, 1, 0)
			check(hidden, 1, 0, 0)
		})
	}
}

// Owner-local catalog ids and revisions can coincide on independent processes.
// A legacy writer updating the same SQLite database cannot confer authority.
func TestDeclarationProofRequiresLiveOwner(t *testing.T) {
	ctx := t.Context()
	dir, root := t.TempDir(), t.TempDir()
	host := Host{DirPath: func() (string, error) { return dir, nil }}
	first, second := NewManager(host), NewManager(host)
	t.Cleanup(func() { first.Clear(context.Background()); second.Clear(context.Background()) })
	file := filepath.Join(root, "a.go")
	testutil.FailErr(t, "write source", os.WriteFile(file, []byte("DECL function Name\n"), 0o600))
	info, err := os.Stat(file)
	testutil.FailErr(t, "source metadata", err)
	idx := &countedCatalog{stubCleanIndex: stubCleanIndex{instance: 1, revision: 1, files: []DiscoveredFile{{Path: "a.go", RevisionKey: CatalogMetaPrefix(info.Size(), info.ModTime()), CatalogMetaOnly: true, Size: info.Size()}}}}
	q := Query{ProjectID: "p", RootID: "r", RootPath: root, Prefix: "Name", Extractor: &testVersionedExtractor{version: "one", suffix: "One"}, OpenCleanIndex: func(context.Context) (CleanIndex, bool) { return idx, true }}
	check := func(owner *Manager, name string, discoveries int) {
		t.Helper()
		before := idx.discoveries
		result, e := owner.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "query shared database", e)
		if result.Incomplete || len(result.Rows) != 1 || result.Rows[0].Name != name || idx.discoveries-before != discoveries {
			t.Fatalf("query %s discoveries=%d result=%+v", name, idx.discoveries-before, result)
		}
	}
	check(first, "NameOne", 1)
	check(first, "NameOne", 0)
	store, err := second.StoreFor("k", "p", "r", root)
	testutil.FailErr(t, "second owner", err)
	db, _, release, err := store.acquireDB(ctx, "one")
	testutil.FailErr(t, "lease second database", err)
	_, err = db.ExecContext(ctx, "UPDATE decl_meta SET catalog_instance=1,catalog_revision=1,verified_scope=3,complete_snapshot=1 WHERE id=1")
	release()
	testutil.FailErr(t, "legacy coverage", err)
	check(second, "NameOne", 1)
	check(second, "NameOne", 0)
	q.Extractor = &testVersionedExtractor{version: "two", suffix: "Two"}
	check(second, "NameTwo", 1)
	q.Extractor = &testVersionedExtractor{version: "one", suffix: "One"}
	check(first, "NameOne", 1)
	check(first, "NameOne", 0)
	// Evict both handles before replacing the database with an exact
	// byte copy. Even identical revision numbers cannot certify a new file.
	second.Clear(ctx)
	owner, err := first.StoreFor("k", "p", "r", root)
	testutil.FailErr(t, "first owner", err)
	owner.drainAndCloseDB()
	saved, err := os.ReadFile(owner.File())
	testutil.FailErr(t, "capture old db", err)
	testutil.FailErr(t, "retain previous inode", os.Rename(owner.File(), owner.File()+".old"))
	testutil.FailErr(t, "replace database", os.WriteFile(owner.File(), saved, 0o600))
	if res, ok, e := first.QueryWarmWithSummary(ctx, "k", q, false, false); ok || e != nil {
		if res.Close != nil {
			res.Close()
		}
		t.Fatalf("replacement unexpectedly certified: ok=%v err=%v", ok, e)
	}
	check(first, "NameOne", 1)
	first.Clear(ctx)
	check(first, "NameOne", 1)
}

// Hold the inode, parser and revision fixed while retiring the generation.
// Probe-only access must neither create metadata nor discard valid rows.
func TestDeclarationLegacyStoreRecovery(t *testing.T) {
	ctx := t.Context()
	mgr := newTestManager(t)
	t.Cleanup(func() { mgr.Clear(context.Background()) })
	root := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\n"), 0o600))
	q := Query{
		ProjectID: "p", RootID: "r", RootPath: root, Prefix: "Watch", Extractor: stubWatchExtractor{},
		WatchState: func(context.Context) WatchProof {
			return WatchProof{Valid: true, BootID: "b", Epoch: 1, Opened: 1, PolicyIdentity: "p"}
		},
	}
	_, err := mgr.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "seed", err)
	store, err := mgr.StoreFor("k", "p", "r", root)
	testutil.FailErr(t, "store", err)
	for _, change := range []string{"UPDATE decl_incarnation SET token=randomblob(16)", "DROP TABLE decl_incarnation"} {
		store.drainAndCloseDB()
		db, err := connectDB(ctx, store.File(), false)
		testutil.FailErr(t, "open existing database", err)
		_, err = db.ExecContext(ctx, change)
		testutil.FailErr(t, "simulate replaced or legacy owner", err)
		testutil.FailErr(t, "close", db.Close())
		if res, ok, e := mgr.QueryWarmWithSummary(ctx, "k", q, false, false); ok || e != nil {
			if res.Close != nil {
				res.Close()
			}
			t.Fatalf("probe after %s ok=%t err=%v", change, ok, e)
		}
		if change == "DROP TABLE decl_incarnation" {
			probe, err := connectDB(ctx, store.File(), false)
			testutil.FailErr(t, "inspect legacy store", err)
			var n int
			testutil.FailErr(t, "probe must leave store unchanged", probe.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_schema WHERE name='decl_incarnation'").Scan(&n))
			testutil.FailErr(t, "close inspection", probe.Close())
			if n != 0 {
				t.Fatal("probe changed schema")
			}
		}
		verified, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "reopen and verify", err)
		if verified.TreeWalks != 1 || verified.FilesScanned != 0 || verified.FilesReused != 1 || len(verified.Rows) != 1 || verified.Rows[0].Name != "WatchSym" {
			t.Fatalf("after %s %+v", change, verified)
		}
		warm, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "warm", err)
		if warm.TreeWalks != 0 || warm.FilesScanned != 0 || len(warm.Rows) != 1 {
			t.Fatalf("unusable new binding: %+v", warm)
		}
	}
}
