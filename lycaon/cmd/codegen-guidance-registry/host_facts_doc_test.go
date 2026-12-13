package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSyncHostFactsDocWriteAndCheckMode(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	if moduleRoot == "" {
		t.Fatal("module root not found")
	}
	eff, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	testutil.FailErr(t, "ResolveStockCatalog", err)

	target := filepath.Join(t.TempDir(), "generated", "host-facts.md")
	if err := syncHostFactsDoc(context.Background(), moduleRoot, target, eff, true); err == nil {
		t.Fatal("expected check mode to fail when target does not exist")
	}
	testutil.FailErr(t, "syncHostFactsDoc write", syncHostFactsDoc(context.Background(), moduleRoot, target, eff, false))
	testutil.FailErr(t, "syncHostFactsDoc check", syncHostFactsDoc(context.Background(), moduleRoot, target, eff, true))

	testutil.FailErr(t, "mutate generated file", os.WriteFile(target, []byte("drifted\n"), 0o600))
	if err := syncHostFactsDoc(context.Background(), moduleRoot, target, eff, true); err == nil {
		t.Fatal("expected check mode to fail after file mutation")
	}
}
