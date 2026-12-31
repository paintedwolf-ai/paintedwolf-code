package hostlock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStoreInstanceLockRefusesSecondHolder(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "store.db")

	claim, err := AcquireStore(dbPath)
	testutil.FailErr(t, "first acquire", err)

	second, err := AcquireStore(dbPath)
	if err == nil {
		second.Release()
		t.Fatal("second engine acquired a store already being served")
	}
	// The shell branches on the sentinel.
	if !errors.Is(err, ErrStoreInstanceLocked) {
		t.Fatalf("error should be ErrStoreInstanceLocked, got %v", err)
	}
	// The message names the store.
	if !strings.Contains(err.Error(), dbPath) {
		t.Fatalf("error should name the store path, got %v", err)
	}

	claim.Release()

	// Releasing hands the store back.
	again, err := AcquireStore(dbPath)
	testutil.FailErr(t, "acquire after release", err)
	again.Release()
}

// The refusal names the holder's pid so a windowless engine can be found.
func TestStoreInstanceLockNamesTheHolder(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "store.db")

	claim, err := AcquireStore(dbPath)
	testutil.FailErr(t, "first acquire", err)
	defer claim.Release()

	_, err = AcquireStore(dbPath)
	if err == nil {
		t.Fatal("second engine acquired a store already being served")
	}
	var locked *StoreLockedError
	if !errors.As(err, &locked) {
		t.Fatalf("error should be a *StoreLockedError, got %T", err)
	}
	if locked.HolderPID != os.Getpid() {
		t.Fatalf("HolderPID = %d want this process %d", locked.HolderPID, os.Getpid())
	}
	if !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Fatalf("error should name the holder pid, got %v", err)
	}
}

// The refusal does not depend on the pid stamp.
func TestStoreInstanceLockRefusesWithoutAStamp(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "store.db")

	claim, err := AcquireStore(dbPath)
	testutil.FailErr(t, "first acquire", err)
	defer claim.Release()

	for _, lockPath := range lockPaths(t, dbPath) {
		testutil.FailErr(t, "remove stamp", os.Remove(holderPIDPath(lockPath)))
	}

	_, err = AcquireStore(dbPath)
	if !errors.Is(err, ErrStoreInstanceLocked) {
		t.Fatalf("error should be ErrStoreInstanceLocked, got %v", err)
	}
	var locked *StoreLockedError
	if !errors.As(err, &locked) || locked.HolderPID != 0 {
		t.Fatalf("HolderPID should be 0 with no stamp, got %v", err)
	}
	if strings.Contains(err.Error(), "pid ") {
		t.Fatalf("message should not claim a pid it does not have, got %v", err)
	}
}

// Release clears the stamp.
func TestStoreInstanceLockClearsStampOnRelease(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "store.db")

	claim, err := AcquireStore(dbPath)
	testutil.FailErr(t, "acquire", err)
	for _, lockPath := range lockPaths(t, dbPath) {
		if _, err := os.Stat(holderPIDPath(lockPath)); err != nil {
			t.Fatalf("holder stamp missing while lock is held: %v", err)
		}
	}

	claim.Release()

	for _, lockPath := range lockPaths(t, dbPath) {
		if _, err := os.Stat(holderPIDPath(lockPath)); !os.IsNotExist(err) {
			t.Fatalf("holder stamp survived release: %v", err)
		}
	}
}

func TestStoreInstanceLockIsPerStore(t *testing.T) {
	dir := t.TempDir()

	claimA, err := AcquireStore(filepath.Join(dir, "a.db"))
	testutil.FailErr(t, "acquire a", err)
	defer claimA.Release()

	// Different stores do not contend.
	claimB, err := AcquireStore(filepath.Join(dir, "b.db"))
	testutil.FailErr(t, "acquire b", err)
	claimB.Release()
}

// storeAlias is a second way to one store: a path beside the store's folder.
type storeAlias func(t *testing.T, base, dir, name string) string

var storeAliases = map[string]storeAlias{
	"same path": func(_ *testing.T, _, dir, name string) string { return filepath.Join(dir, name) },
	"linked directory": func(t *testing.T, base, dir, name string) string {
		link := filepath.Join(base, "linked")
		testutil.FailErr(t, "link the directory", os.Symlink(dir, link))
		return filepath.Join(link, name)
	},
	"linked store file": func(t *testing.T, base, dir, name string) string {
		link := filepath.Join(base, "elsewhere.db")
		testutil.FailErr(t, "link the store", os.Symlink(filepath.Join(dir, name), link))
		return link
	},
	"relative link through a linked directory": func(t *testing.T, base, dir, name string) string {
		testutil.FailErr(t, "create a folder", os.MkdirAll(filepath.Join(base, "deep", "er"), 0o700))
		testutil.FailErr(t, "link the store", os.Symlink(filepath.Join("..", "..", filepath.Base(dir), name), filepath.Join(base, "deep", "er", "link.db")))
		testutil.FailErr(t, "link the folder", os.Symlink(filepath.Join(base, "deep", "er"), filepath.Join(base, "short")))
		return filepath.Join(base, "short", "link.db")
	},
	"directory in other letter case": func(_ *testing.T, base, dir, name string) string {
		return filepath.Join(base, strings.ToUpper(filepath.Base(dir)), name)
	},
	"file in other letter case": func(_ *testing.T, _, dir, name string) string {
		return filepath.Join(dir, strings.ToUpper(name))
	},
}

// foldsCase reports whether dir's file system takes both letter cases for one name.
func foldsCase(t *testing.T, dir string) bool {
	t.Helper()
	testutil.FailErr(t, "write a probe", os.WriteFile(filepath.Join(dir, "probe"), nil, 0o600))
	_, err := os.Stat(filepath.Join(dir, "PROBE"))
	return err == nil
}

// One store has one engine, whichever of its paths each engine was started
// with, and also when both start at once where no store exists yet.
func TestOneStoreHasOneEngineByEveryPathToIt(t *testing.T) {
	for name, alias := range storeAliases {
		for _, exists := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, store exists %t", name, exists), func(t *testing.T) {
				base := t.TempDir()
				if strings.Contains(name, "letter case") && !foldsCase(t, base) {
					return // Here the other spelling names another store.
				}
				dir := filepath.Join(base, "data")
				testutil.FailErr(t, "create the directory", os.Mkdir(dir, 0o700))
				first := filepath.Join(dir, "store.db")
				if exists {
					testutil.FailErr(t, "create the store", os.WriteFile(first, nil, 0o600))
				}
				paths := []string{first, alias(t, base, dir, "store.db")}

				claims, errs := make([]*Claim, len(paths)), make([]error, len(paths))
				start := make(chan struct{})
				var engines sync.WaitGroup
				for i, path := range paths {
					engines.Go(func() {
						<-start
						claims[i], errs[i] = AcquireStore(path)
					})
				}
				close(start)
				engines.Wait()

				held := 0
				for i, claim := range claims {
					if errs[i] == nil {
						held++
						t.Cleanup(claim.Release)
					} else if !errors.Is(errs[i], ErrStoreInstanceLocked) {
						t.Errorf("claim by %s: %v", paths[i], errs[i])
					}
				}
				if held != 1 {
					t.Fatalf("%d engines hold the store of %v", held, paths)
				}
			})
		}
	}
}

// A released engine knows only the lock named after the path as written. It and
// this engine exclude each other, and a refused claim keeps nothing.
func TestAReleasedEngineExcludesThisOne(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "store.db")
	paths := lockPaths(t, dbPath)
	released, held, err := takeLock(paths[1])
	testutil.FailErr(t, "claim as a released engine", err)
	if !held {
		t.Fatal("a free lock was refused")
	}
	if _, err := AcquireStore(dbPath); !errors.Is(err, ErrStoreInstanceLocked) {
		t.Fatalf("claim beside a released engine: %v", err)
	}
	first, held, err := takeLock(paths[0])
	if err != nil || !held {
		t.Fatalf("the refused claim kept the store's lock: held %v, %v", held, err)
	}
	first.release()
	released.release()

	claim, err := AcquireStore(dbPath)
	testutil.FailErr(t, "claim after the released engine", err)
	defer claim.Release()
	if _, held, err := takeLock(paths[1]); err != nil || held {
		t.Fatalf("a released engine could claim: held %v, %v", held, err)
	}
}

// No engine serves a store that it cannot lock.
func TestAStoreThatCannotBeLockedIsRefused(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, base string) string{
		"locks is a file": func(t *testing.T, base string) string {
			testutil.FailErr(t, "write a file", os.WriteFile(filepath.Join(base, "locks"), nil, 0o600))
			return filepath.Join(base, "store.db")
		},
		"the linked store has none": func(t *testing.T, base string) string {
			dir := filepath.Join(base, "real")
			testutil.FailErr(t, "create the folder", os.Mkdir(dir, 0o700))
			testutil.FailErr(t, "write a file", os.WriteFile(filepath.Join(dir, "locks"), nil, 0o600))
			testutil.FailErr(t, "link the store", os.Symlink(filepath.Join(dir, "store.db"), filepath.Join(base, "store.db")))
			return filepath.Join(base, "store.db")
		},
		"the link leads nowhere": func(t *testing.T, base string) string {
			testutil.FailErr(t, "link the store", os.Symlink(filepath.Join(base, "missing", "store.db"), filepath.Join(base, "store.db")))
			return filepath.Join(base, "store.db")
		},
		"the link leads to itself": func(t *testing.T, base string) string {
			path := filepath.Join(base, "store.db")
			testutil.FailErr(t, "link the store", os.Symlink(path, path))
			return path
		},
	} {
		t.Run(name, func(t *testing.T) {
			dbPath := prepare(t, t.TempDir())
			claim, err := AcquireStore(dbPath)
			if err == nil {
				claim.Release()
				t.Fatal("a store without a lock was claimed")
			}
			if errors.Is(err, ErrStoreInstanceLocked) || !strings.Contains(err.Error(), dbPath) {
				t.Fatalf("the refusal does not name the store and its reason: %v", err)
			}
		})
	}
}

// Losing either lock file loses the claim, and so does a store path that leads
// to another store by the time the store is opened.
func TestAClaimWatchesBothLocks(t *testing.T) {
	for i := range 2 {
		t.Run(fmt.Sprintf("lock %d", i), func(t *testing.T) {
			dbPath, claim := claimedStore(t, t.TempDir())
			path := lockPaths(t, dbPath)[i]
			testutil.FailErr(t, "remove the lock file", os.Remove(path))
			testutil.FailErr(t, "write another", os.WriteFile(path, nil, 0o600))
			for name, check := range map[string]func() error{"verify": claim.Verify, "bind": claim.BindStore} {
				if err := check(); !errors.Is(err, ErrStoreClaimLost) {
					t.Errorf("%s: %v", name, err)
				}
			}
		})
	}
	t.Run("the link leads elsewhere", func(t *testing.T) {
		base := t.TempDir()
		link := filepath.Join(base, "store.db")
		for _, dir := range []string{"one", "two"} {
			testutil.FailErr(t, "create a folder", os.MkdirAll(filepath.Join(base, dir, "locks"), 0o700))
			testutil.FailErr(t, "create a store", os.WriteFile(filepath.Join(base, dir, "store.db"), nil, 0o600))
		}
		testutil.FailErr(t, "link the store", os.Symlink(filepath.Join(base, "one", "store.db"), link))
		claim, err := AcquireStore(link)
		testutil.FailErr(t, "claim the store", err)
		defer claim.Release()
		testutil.FailErr(t, "remove the link", os.Remove(link))
		testutil.FailErr(t, "link the other store", os.Symlink(filepath.Join(base, "two", "store.db"), link))
		if err := claim.BindStore(); !errors.Is(err, ErrStoreClaimLost) {
			t.Fatalf("bind another store: %v", err)
		}
	})
}

func lockPaths(t *testing.T, dbPath string) []string {
	t.Helper()
	paths, err := storeLockPaths(dbPath)
	testutil.FailErr(t, "lock paths", err)
	return paths
}

func TestStoreInstanceLockPathsStayOutOfTheStoreDir(t *testing.T) {
	for _, path := range lockPaths(t, filepath.Join(t.TempDir(), "store.db")) {
		// The config root holds only inventoried files; locks live in locks/.
		if got := filepath.Base(filepath.Dir(path)); got != "locks" {
			t.Fatalf("lock parent dir = %q want locks", got)
		}
		if !strings.HasSuffix(path, ".engine.lock") {
			t.Fatalf("lock path = %q want a .engine.lock suffix", path)
		}
		// The stamp is a sibling because a Windows byte-range lock blocks reads.
		if stamp := holderPIDPath(path); stamp == path || !strings.HasSuffix(stamp, ".engine.pid") {
			t.Fatalf("holder stamp path = %q want a distinct .engine.pid sibling", stamp)
		}
	}
}

func claimedStore(t *testing.T, dir string) (string, *Claim) {
	t.Helper()
	dbPath := filepath.Join(dir, "store.db")
	claim, err := AcquireStore(dbPath)
	testutil.FailErr(t, "acquire", err)
	testutil.FailErr(t, "create store", os.WriteFile(dbPath, []byte("store"), 0o600))
	testutil.FailErr(t, "bind store", claim.BindStore())
	t.Cleanup(claim.Release)
	return dbPath, claim
}

func TestClaimVerifiesWhileTheStorePathIsIntact(t *testing.T) {
	_, claim := claimedStore(t, t.TempDir())
	testutil.FailErr(t, "verify intact claim", claim.Verify())
}

// A data directory renamed aside and reused by a new engine at the same path
// leaves the old engine holding a store its paths no longer reach.
func TestClaimIsLostWhenTheDataDirectoryIsReplacedByAnotherEngine(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "data")
	testutil.FailErr(t, "create data dir", os.Mkdir(dir, 0o700))
	_, stale := claimedStore(t, dir)

	testutil.FailErr(t, "rename data dir aside", os.Rename(dir, filepath.Join(parent, "data-old")))
	testutil.FailErr(t, "recreate data dir", os.Mkdir(dir, 0o700))
	fresh, err := AcquireStore(filepath.Join(dir, "store.db"))
	testutil.FailErr(t, "new engine acquires the reused path", err)
	defer fresh.Release()

	err = stale.Verify()
	var lost *ClaimLostError
	if !errors.As(err, &lost) || !errors.Is(err, ErrStoreClaimLost) {
		t.Fatalf("stale claim should be lost, got %v", err)
	}
	testutil.FailErr(t, "the new engine's claim is unaffected", fresh.Verify())

	// The stamp at the reused path belongs to the new engine.
	stale.Release()
	for _, lockPath := range lockPaths(t, filepath.Join(dir, "store.db")) {
		if _, err := os.Stat(holderPIDPath(lockPath)); err != nil {
			t.Fatalf("stale release removed the new engine's holder stamp: %v", err)
		}
	}
}

func TestClaimIsLostWhenTheDataDirectoryIsRenamedAway(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "data")
	testutil.FailErr(t, "create data dir", os.Mkdir(dir, 0o700))
	_, claim := claimedStore(t, dir)

	testutil.FailErr(t, "rename data dir away", os.Rename(dir, filepath.Join(parent, "data-old")))

	var lost *ClaimLostError
	if err := claim.Verify(); !errors.As(err, &lost) {
		t.Fatalf("claim should be lost, got %v", err)
	}
}

func TestClaimIsLostWhenTheStoreFileIsReplaced(t *testing.T) {
	dbPath, claim := claimedStore(t, t.TempDir())

	testutil.FailErr(t, "remove store", os.Remove(dbPath))
	testutil.FailErr(t, "write another store", os.WriteFile(dbPath, []byte("other"), 0o600))

	var lost *ClaimLostError
	if err := claim.Verify(); !errors.As(err, &lost) {
		t.Fatalf("claim should be lost, got %v", err)
	}
}

// An uninspectable path is not a loss, but nothing is proven either.
func TestClaimDistinguishesUnreadablePathsFromLoss(t *testing.T) {
	dir := t.TempDir()
	_, claim := claimedStore(t, dir)
	testutil.FailErr(t, "hide the lock directory", os.Chmod(filepath.Join(dir, "locks"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "locks"), 0o700) })

	err := claim.Verify()
	var lost *ClaimLostError
	if err == nil || errors.As(err, &lost) {
		t.Fatalf("an unreadable lock path is an inspection failure, not a loss: %v", err)
	}
}

func TestLostReturnsWhenTheStoreClaimIsReplaced(t *testing.T) {
	dbPath, claim := claimedStore(t, t.TempDir())
	testutil.FailErr(t, "remove store", os.Remove(dbPath))
	testutil.FailErr(t, "write another store", os.WriteFile(dbPath, []byte("other"), 0o600))

	ctx := t.Context()
	err := claim.Lost(ctx, time.Millisecond)
	if !errors.Is(err, ErrStoreClaimLost) {
		t.Fatalf("Lost should report the loss, got %v", err)
	}
}

func TestLostStopsWithItsContext(t *testing.T) {
	_, claim := claimedStore(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := claim.Lost(ctx, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("Lost should return the context error, got %v", err)
	}
}
