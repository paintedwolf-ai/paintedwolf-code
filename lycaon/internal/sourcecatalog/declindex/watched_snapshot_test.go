package declindex

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

type stubWatchExtractor struct{}

func (stubWatchExtractor) ParserVersion() string { return "watch-v1" }

func (stubWatchExtractor) Provides(context.Context, string, []byte) bool { return true }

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
		BootID: "boot-1",
		Epoch:  10,
		Opened: 1,
		Valid:  true,
	}
	policy := "policy-a"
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
			Boundary:   Boundary{Identity: policy},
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
		name       string
		nextProof  WatchProof
		nextPolicy string
	}{
		{
			name:      "incomplete coverage or fault (Valid=false)",
			nextProof: WatchProof{},
		},
		{
			name: "watch loss and reattachment (Opened changed)",
			nextProof: WatchProof{
				BootID: "boot-1", Epoch: 10, Opened: 2, Valid: true,
			},
		},
		{
			name: "BootID transition",
			nextProof: WatchProof{
				BootID: "boot-2", Epoch: 10, Opened: 2, Valid: true,
			},
		},
		{
			name: "Epoch advance",
			nextProof: WatchProof{
				BootID: "boot-2", Epoch: 11, Opened: 2, Valid: true,
			},
		},
		{
			name: "Policy change",
			nextProof: WatchProof{
				BootID: "boot-2", Epoch: 11, Opened: 2, Valid: true,
			},
			nextPolicy: "policy-b",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, err := mgr.Enumerate(ctx, "k-watch", makeQuery())
			testutil.FailErr(t, "pre-transition enumerate", err)
			if before.TreeWalks != 0 {
				t.Fatalf("pre-transition walks = %d, want 0", before.TreeWalks)
			}

			// Apply the watch-state transition.
			setProof(tc.nextProof)
			if tc.nextPolicy != "" {
				policy = tc.nextPolicy
			}

			// Enumerate must walk to re-verify under the new state.
			res, err := mgr.Enumerate(ctx, "k-watch", makeQuery())
			testutil.FailErr(t, "post-transition enumerate", err)
			if res.TreeWalks != 1 || res.FilesScanned != 0 {
				t.Fatalf("post-transition enumerate = walks=%d scanned=%d, want 1/0", res.TreeWalks, res.FilesScanned)
			}
			if len(res.Rows) == 0 || !reflect.DeepEqual(res.Rows, before.Rows) {
				t.Fatalf("post-transition rows = %+v, want %+v", res.Rows, before.Rows)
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
					BootID: "boot-1", Epoch: 10, Opened: 1, Valid: true,
				})
				_, err = mgr.Enumerate(ctx, "k-watch", makeQuery())
				testutil.FailErr(t, "restore valid warm snapshot", err)
			}
		})
	}
}

// The caller's file check runs inside the query, after the first proof check.
// A transition there must expire the whole answer.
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
			proof := WatchProof{Valid: true, BootID: "boot", Epoch: 1, Opened: 1}
			q := Query{ProjectID: "p", RootID: "r", RootPath: root, Prefix: "Watch", Extractor: stubWatchExtractor{}, WatchState: func(context.Context) WatchProof { return proof }}
			cold, err := mgr.Enumerate(ctx, "key", q)
			testutil.FailErr(t, "seed watch", err)
			if len(cold.Rows) != 1 {
				t.Fatalf("initial rows %v", cold.Rows)
			}
			asked := 0
			q.Admits = func(string) bool {
				if asked++; asked == 1 {
					testutil.FailErr(t, "remove source", os.Remove(source))
					switch change {
					case "coverage":
						proof.Valid = false
					case "dirty":
						mgr.Invalidate(func(string) ([]string, bool) { return nil, true })
					case "detach":
						fenced = true
					}
				}
				return true
			}
			got, err := mgr.Enumerate(ctx, "key", q)
			if !errors.Is(err, pagedview.ErrExpired) || len(got.Rows) != 0 || asked != 1 {
				t.Fatalf("expired lookup rows=%v err=%v asked=%d", got.Rows, err, asked)
			}
			if !fenced {
				q.Admits = nil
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
			mgr.Invalidate(func(string) ([]string, bool) { return nil, true })
		}
		return WatchProof{Valid: true, BootID: "boot", Epoch: 1, Opened: 1}
	}}
	first, err := mgr.Enumerate(ctx, "key", q)
	testutil.FailErr(t, "enumerate during invalidation", err)
	if first.Incomplete || len(first.Rows) != 1 || proofs != 2 {
		t.Fatalf("first answer %+v after %d proofs", first, proofs)
	}
	for _, want := range []int{1, 0} {
		next, err := mgr.Enumerate(ctx, "key", q)
		testutil.FailErr(t, "enumerate after invalidation", err)
		if next.TreeWalks != want || len(next.Rows) != 1 {
			t.Fatalf("walks=%d rows=%d, want %d walks and 1 row", next.TreeWalks, len(next.Rows), want)
		}
	}
}

type stubCleanIndex struct {
	instance uint64
	revision uint64
	files    []DiscoveredFile
}

func (s *stubCleanIndex) Instance() uint64 { return s.instance }
func (s *stubCleanIndex) Revision() uint64 { return s.revision }
func (s *stubCleanIndex) ValidateCoverage(ctx context.Context) (uint64, uint64, bool) {
	if ctx.Err() != nil {
		return 0, 0, false
	}
	return s.instance, s.revision, true
}
func (s *stubCleanIndex) DiscoverFiles(context.Context) ([]DiscoveredFile, error) {
	return append([]DiscoveredFile(nil), s.files...), nil
}
func (s *stubCleanIndex) Close() error { return nil }

type countedCatalog struct {
	stubCleanIndex
	discoveries int
}

func (c *countedCatalog) DiscoverFiles(ctx context.Context) ([]DiscoveredFile, error) {
	c.discoveries++
	return c.stubCleanIndex.DiscoverFiles(ctx)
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
				cat.files = append(cat.files, DiscoveredFile{Path: name})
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
					return WatchProof{Valid: true, BootID: "b", Epoch: 1, Opened: 1}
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

// What a search left out behind a boundary is not proved for one without it.
func TestCoverageHoldsForItsBoundaryOnly(t *testing.T) {
	for _, source := range []string{"watch", "catalog"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			cat := &countedCatalog{stubCleanIndex: stubCleanIndex{instance: 1, revision: 1}}
			for _, name := range []string{"a.go", "lib/b.go"} {
				file := filepath.Join(root, name)
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o755))
				testutil.FailErr(t, "write source", os.WriteFile(file, []byte("package p\n"), 0o600))
				cat.files = append(cat.files, DiscoveredFile{Path: name})
			}
			mgr := newTestManager(t)
			t.Cleanup(func() { mgr.Clear(context.Background()) })
			q := Query{ProjectID: "p", RootID: "r", RootPath: root, Extractor: stubWatchExtractor{}, Prefix: "Watch"}
			if source == "catalog" {
				q.OpenCleanIndex = func(context.Context) (CleanIndex, bool) { return cat, true }
			} else {
				q.WatchState = func(context.Context) WatchProof {
					return WatchProof{Valid: true, BootID: "b", Epoch: 1, Opened: 1}
				}
			}
			bounded := Boundary{Identity: "lib on demand", Path: func(dir string) string {
				if dir == "lib" {
					return "lib"
				}
				return ""
			}}
			for _, step := range []struct {
				boundary Boundary
				rows     int
			}{{bounded, 1}, {Boundary{}, 2}, {bounded, 1}} {
				q.Boundary = step.boundary
				result, err := mgr.Enumerate(t.Context(), "k", q)
				testutil.FailErr(t, "enumerate", err)
				if result.Unscanned || len(result.Rows) != step.rows {
					t.Fatalf("boundary %q: %+v, want %d complete rows", step.boundary.Identity, result, step.rows)
				}
			}
		})
	}
}

// Process-local catalog ids and revisions can coincide on independent processes,
// so one manager's proof says nothing to another that opens the same database.
func TestDeclarationProofRequiresLiveManager(t *testing.T) {
	ctx := t.Context()
	dir, root := t.TempDir(), t.TempDir()
	host := Host{DirPath: func() (string, error) { return dir, nil }}
	first, second := NewManager(host), NewManager(host)
	t.Cleanup(func() { first.Clear(context.Background()); second.Clear(context.Background()) })
	file := filepath.Join(root, "a.go")
	testutil.FailErr(t, "write source", os.WriteFile(file, []byte("DECL function Name\n"), 0o600))
	idx := &countedCatalog{stubCleanIndex: stubCleanIndex{instance: 1, revision: 1, files: []DiscoveredFile{{Path: "a.go"}}}}
	q := Query{ProjectID: "p", RootID: "r", RootPath: root, Prefix: "Name", Extractor: &testVersionedExtractor{version: "one", suffix: "One"}, OpenCleanIndex: func(context.Context) (CleanIndex, bool) { return idx, true }}
	check := func(mgr *Manager, name string, discoveries int) {
		t.Helper()
		before := idx.discoveries
		result, e := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "query shared database", e)
		if result.Incomplete || len(result.Rows) != 1 || result.Rows[0].Name != name || idx.discoveries-before != discoveries {
			t.Fatalf("query %s discoveries=%d result=%+v", name, idx.discoveries-before, result)
		}
	}
	check(first, "NameOne", 1)
	check(first, "NameOne", 0)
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
	store, err := first.StoreFor(ctx, Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root})
	testutil.FailErr(t, "first store", err)
	store.drainAndCloseDB()
	saved, err := os.ReadFile(store.File())
	testutil.FailErr(t, "capture old db", err)
	testutil.FailErr(t, "retain previous inode", os.Rename(store.File(), store.File()+".old"))
	testutil.FailErr(t, "replace database", os.WriteFile(store.File(), saved, 0o600))
	check(first, "NameOne", 1)
	first.Clear(ctx)
	check(first, "NameOne", 1)
}

// The inode, parser and revision stay the same while the database becomes a
// different one. Its rows are kept, but each file is checked again.
func TestDeclarationsAreVerifiedAgainInARecreatedDatabase(t *testing.T) {
	ctx := t.Context()
	mgr := newTestManager(t)
	t.Cleanup(func() { mgr.Clear(context.Background()) })
	root := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\n"), 0o600))
	q := Query{
		ProjectID: "p", RootID: "r", RootPath: root, Prefix: "Watch", Extractor: stubWatchExtractor{},
		WatchState: func(context.Context) WatchProof {
			return WatchProof{Valid: true, BootID: "b", Epoch: 1, Opened: 1}
		},
	}
	_, err := mgr.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "seed", err)
	store, err := mgr.StoreFor(ctx, Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root})
	testutil.FailErr(t, "store", err)
	for _, change := range []string{"UPDATE decl_incarnation SET token=randomblob(16)", "DROP TABLE decl_incarnation"} {
		store.drainAndCloseDB()
		db, err := openDB(ctx, store.File())
		testutil.FailErr(t, "open existing database", err)
		_, err = db.ExecContext(ctx, change)
		testutil.FailErr(t, "simulate replaced or legacy store", err)
		testutil.FailErr(t, "close", db.Close())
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

// passingFailure fails for one file until the cause is gone.
type passingFailure struct {
	gone bool
	mu   sync.Mutex
	read []string
}

func (*passingFailure) ParserVersion() string { return "v" }

func (*passingFailure) Provides(context.Context, string, []byte) bool { return true }

func (e *passingFailure) ExtractDeclarations(_ context.Context, rel string, _ []byte) DeclarationExtraction {
	e.mu.Lock()
	e.read = append(e.read, rel)
	e.mu.Unlock()
	if rel == "late.go" && !e.gone {
		return DeclarationExtraction{Supported: true, Err: errors.New("out of time")}
	}
	return DeclarationExtraction{Supported: true, Declarations: []ExtractedDeclaration{{Name: rel, Kind: "function", Line: 1}}}
}

// A failure that may pass is not settled by unchanged files: a scan tries that
// file again and only that one. A lookup that cannot scan says so, and so does a
// question about facts, which leaves the file to the background.
func TestPassingFailureStaysOpenUnderAnUnchangedProof(t *testing.T) {
	for _, proof := range []string{"watch", "catalog"} {
		t.Run(proof, func(t *testing.T) {
			mgr, ext := newTestManager(t), &passingFailure{}
			t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })
			root := t.TempDir()
			var files []DiscoveredFile
			for _, rel := range []string{"late.go", "near.go"} {
				file := filepath.Join(root, rel)
				testutil.FailErr(t, "write "+rel, os.WriteFile(file, []byte("package a\n"), 0o600))
				info, err := os.Lstat(file)
				testutil.FailErr(t, "stat "+rel, err)
				files = append(files, DiscoveredFile{Path: rel, Size: info.Size(), RevisionKey: FormatRevisionKey(info, mgr.stampOf(info))})
			}
			ask := func(way string) DeclarationResult {
				ext.read = nil
				req := Query{ProjectID: "p", RootID: "r", RootPath: root, Scope: Scope{HumanAudience: true, IncludeHidden: true}, Extractor: ext, WarmOnly: way == "lookup", BackgroundWarm: way == "filling"}
				if proof == "watch" {
					req.WatchState = func(context.Context) WatchProof {
						return WatchProof{BootID: "boot", Epoch: 1, Opened: 1, Valid: true}
					}
				} else {
					req.OpenCleanIndex = func(context.Context) (CleanIndex, bool) {
						return &stubCleanIndex{instance: 1, revision: 1, files: files}, true
					}
				}
				if way == "question" || way == "filling" {
					res, err := mgr.ReadFacts(t.Context(), "k", req, FactQuery{}, func(FactSnapshot) error { return nil })
					testutil.FailErr(t, way, err)
					return res
				}
				res, err := mgr.Enumerate(t.Context(), "k", req)
				testutil.FailErr(t, way, err)
				return res
			}
			check := func(step string, res DeclarationResult, open bool, rows int, read ...string) {
				t.Helper()
				if res.Retry != open || res.Incomplete != open || res.Unscanned || len(res.Rows) != rows || !slices.Equal(ext.read, read) {
					t.Errorf("%s: retry %t, incomplete %t, unscanned %t, %d rows, read %v; want open %t, %d rows, read %v",
						step, res.Retry, res.Incomplete, res.Unscanned, len(res.Rows), ext.read, open, rows, read)
				}
			}
			ask("scan")
			check("lookup without a scan", ask("lookup"), true, 1)
			check("scan while the cause lasts", ask("scan"), true, 1, "late.go")
			check("question while the cause lasts", ask("question"), true, 0)
			check("filling while the cause lasts", ask("filling"), true, 0, "late.go")

			started, release := make(chan struct{}), make(chan struct{})
			mgr.Warm(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root}, ext, func(context.Context) {
				close(started)
				<-release
			})
			testutil.AwaitClosed(t, "warm worker admitted", started)
			check("lookup during a scan", ask("lookup"), true, 1)
			close(release)

			ext.gone = true
			check("lookup before a scan", ask("lookup"), true, 1)
			check("question before a scan", ask("question"), true, 0)
			check("filling after the cause", ask("filling"), false, 0, "late.go")
			check("question after it", ask("question"), false, 0)
			check("scan after it", ask("scan"), false, 2)
			check("lookup after the scan", ask("lookup"), false, 2)
			check("another scan", ask("scan"), false, 2)
		})
	}
}

// Declarations go when no regular file stands at their path any more, whatever
// took its place, and stay when nobody could look.
func TestDeclarationsGoWithTheirFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(root string) error
		stays   bool
	}{
		{"nothing", func(string) error { return nil }, false},
		{"link", func(root string) error { return os.Symlink("../kept.go", filepath.Join(root, "sub", "a.go")) }, false},
		{"folder", func(root string) error { return os.Mkdir(filepath.Join(root, "sub", "a.go"), 0o700) }, false},
		{"link above", func(root string) error {
			sub := filepath.Join(root, "sub")
			return errors.Join(os.Rename(sub, filepath.Join(root, "moved")), os.WriteFile(filepath.Join(root, "moved", "a.go"), []byte("package a\n"), 0o600), os.Symlink("moved", sub))
		}, false},
		{"file above", func(root string) error {
			sub := filepath.Join(root, "sub")
			return errors.Join(os.Remove(sub), os.WriteFile(sub, []byte("text"), 0o600))
		}, false},
		{"closed folder", func(root string) error { return os.Chmod(filepath.Join(root, "sub"), 0) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.stays && os.Geteuid() == 0 {
				t.Skip("root can look into a closed folder")
			}
			root := t.TempDir()
			sub := filepath.Join(root, "sub")
			testutil.FailErr(t, "create folder", os.Mkdir(sub, 0o700))
			for _, rel := range []string{"kept.go", "sub/a.go"} {
				testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(root, rel), []byte("package a\n"), 0o600))
			}
			mgr := newTestManager(t)
			t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })
			stored := func() (paths []string) {
				q := Query{ProjectID: "p", RootID: "r", RootPath: root, Scope: Scope{HumanAudience: true, IncludeHidden: true}, Extractor: stubWatchExtractor{}}
				_, err := mgr.Enumerate(t.Context(), "k", q)
				testutil.FailErr(t, "enumerate", err)
				store, err := mgr.StoreFor(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root})
				testutil.FailErr(t, "open store", err)
				db, _, release, err := store.acquireDB(t.Context(), "watch-v1")
				testutil.FailErr(t, "open database", err)
				defer release()
				files, _, err := loadFiles(t.Context(), db)
				testutil.FailErr(t, "read files", err)
				return slices.Sorted(maps.Keys(files))
			}
			if got := stored(); !slices.Contains(got, "sub/a.go") {
				t.Fatalf("stored %v, want sub/a.go", got)
			}
			if !tc.stays {
				testutil.FailErr(t, "remove the file", os.Remove(filepath.Join(sub, "a.go")))
			}
			testutil.FailErr(t, "replace", tc.replace(root))
			got := stored()
			if tc.stays {
				testutil.FailErr(t, "open the folder", os.Chmod(sub, 0o700))
			}
			if slices.Contains(got, "sub/a.go") != tc.stays || !slices.Contains(got, "kept.go") {
				t.Errorf("stored %v, want sub/a.go kept = %t", got, tc.stays)
			}
		})
	}
}

func TestSubtreeAndDraftsNeverProveTheRestOfTheRoot(t *testing.T) {
	mgr, root := newTestManager(t), t.TempDir()
	for _, name := range []string{"a.go", "b.go"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte("DECL function Saved"), 0o600))
	}
	q := Query{
		ProjectID: "p", RootID: "r", RootPath: root, Extractor: &testVersionedExtractor{version: "v1"},
		WatchState: func(context.Context) WatchProof { return WatchProof{Valid: true, BootID: "b", Epoch: 1, Opened: 1} },
	}
	drafts := DeclarationDraftOverlay{"a.go": []byte("DECL function Edited"), "c.go": []byte("DECL function New")}
	for _, step := range []struct {
		subtree string
		drafts  DeclarationDraftOverlay
		want    map[string]string
	}{
		{"a.go", nil, map[string]string{"a.go": "Saved"}},
		{"", nil, map[string]string{"a.go": "Saved", "b.go": "Saved"}},
		{"a.go", drafts, map[string]string{"a.go": "Edited"}},
		{"", drafts, map[string]string{"a.go": "Edited", "b.go": "Saved", "c.go": "New"}},
		{"", nil, map[string]string{"a.go": "Saved", "b.go": "Saved"}},
	} {
		q.SubtreePrefix, q.Drafts = step.subtree, step.drafts
		res, err := mgr.Enumerate(t.Context(), "k", q)
		testutil.FailErr(t, "enumerate", err)
		got := map[string]string{}
		for _, r := range res.Rows {
			got[r.Path] = r.Name
		}
		if res.Incomplete || len(res.Rows) != len(step.want) || !maps.Equal(got, step.want) {
			t.Errorf("subtree %q with %d drafts gave %+v, want %v", step.subtree, len(step.drafts), res, step.want)
		}
	}
}
