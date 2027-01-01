package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

// The rule follows a hold through the calls made under it, and ends with it.
func TestCatalogLocksGuardMemoryOnly(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "catalog-locks-guard-memory-only")
	for _, tc := range []struct {
		name, body string
		want       invariantstest.Outcome
	}{
		{"read before the lock", "func (c *TreeStores) use() { where(); c.mu.Lock(); c.trees = nil; c.mu.Unlock() }", invariantstest.Passes},
		{"read between two holds", "func (c *TreeStores) use() { c.mu.Lock(); c.mu.Unlock(); where(); c.mu.Lock(); c.mu.Unlock() }", invariantstest.Passes},
		{"pass started under the lock", "func (c *TreeStores) use() { c.mu.Lock(); defer c.mu.Unlock(); go where() }", invariantstest.Passes},
		{"read under the lock", "func (c *TreeStores) use() { c.mu.Lock(); _, _ = os.Stat(\"a\"); c.mu.Unlock() }", invariantstest.Violates},
		{"read by a helper", "func (c *TreeStores) use() { c.mu.Lock(); defer c.mu.Unlock(); where() }", invariantstest.Violates},
		{"read under a counted lock", "func (c *TreeStores) use() { counts.LockCounted(&c.mu); where(); c.mu.Unlock() }", invariantstest.Violates},
		{"read under a store's lock", "func (s *indexStore) use() { s.mu.Lock(); defer s.mu.Unlock(); where() }", invariantstest.Violates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/counts/counts.go":     "package counts\n\nimport \"sync\"\n\nfunc LockCounted(mu *sync.Mutex) { mu.Lock() }\n",
				"lycaon/internal/repochange/trees.go":  "package repochange\n\nimport \"sync\"\n\nvar privateTrees struct{ sync.RWMutex }\n",
				"lycaon/internal/sourcecatalog/use.go": catalogLockFixture + tc.body + "\n",
			}), rule)
			invariantstest.Expect(t, result, tc.want, 0)
		})
	}
}

const catalogLockFixture = `package sourcecatalog

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/counts"
)

type (
	rootPlaces                 struct{}
	Catalog                    struct{ mu sync.Mutex }
	storeCore                  struct{ mu sync.Mutex }
	indexStore                 struct{ storeCore }
	literalIndexCache          struct{ fileMu sync.Mutex }
	sharedStructureCoordinator struct{ mu sync.Mutex }
	navigationResources        struct{ mu sync.Mutex }
	TreeStores                 struct {
		mu            sync.Mutex
		treeLifecycle sync.RWMutex
		trees         map[string]int
	}
)

var (
	_ = os.Stat
	_ = counts.LockCounted
)

func where() { _, _ = filepath.EvalSymlinks("a") }

`
