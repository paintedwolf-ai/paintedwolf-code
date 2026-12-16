package detectionpack

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every declared OS credential store is key material, and every readable store
// is a declared OS credential store.
func TestBundledOSCredentialStoresAreDeclaredKeyMaterial(t *testing.T) {
	keys, err := BundledKeyMaterialPaths()
	testutil.FailErr(t, "BundledKeyMaterialPaths failed", err)
	stores, err := BundledOSCredentialStores()
	testutil.FailErr(t, "BundledOSCredentialStores failed", err)
	if len(stores.Paths) == 0 || len(stores.Readable) == 0 {
		t.Fatalf("key-material pack declares no OS credential stores: %+v", stores)
	}
	for _, path := range stores.Paths {
		if !slices.Contains(keys, path) {
			t.Errorf("OS credential store %s is not a key-material path", path)
		}
	}
	for _, path := range stores.Readable {
		if !slices.Contains(stores.Paths, path) {
			t.Errorf("readable store %s is not a declared OS credential store", path)
		}
	}
}

func TestReadableStoreMustBeAnOSCredentialStore(t *testing.T) {
	rules := []Rule{{ID: "readable-only", Supported: true, Tags: []string{TagOSCredentialStoreReadable}}}
	if _, err := osCredentialStoresFromRules(rules); err == nil {
		t.Fatal("a readable store outside the OS credential stores was accepted")
	}
}
