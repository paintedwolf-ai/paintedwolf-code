package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/detectionpack"
)

func syntheticDetectionCatalog(packs ...detectionpack.Pack) *detectionpack.Catalog {
	return &detectionpack.Catalog{Packs: packs}
}

func syntheticProvider(id, sourcePack, outputPack, ruleSlug string) structuredCloudProvider {
	return structuredCloudProvider{
		ID:             id,
		SourcePack:     sourcePack,
		OutputPack:     outputPack,
		Label:          "Synthetic " + id,
		Description:    "Synthetic cloud provider for preservation tests.",
		FixtureTool:    "cloud_api",
		FixtureSubject: "synthetic-target",
		ReadOperation:  "read_item",
		Sources: []structuredCloudSource{{
			Name:      "Synthetic Cloud Docs",
			URL:       "https://example.invalid/cloud",
			Retrieved: "2026-12-28",
			Licence:   "MIT",
		}},
		Rules: []structuredCloudRule{{
			SourceRule: ruleSlug,
			Variants: []structuredCloudVariant{{
				Operations: []string{"delete_item"},
			}},
		}},
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test temp path
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestStructuredCloudPreflightPreservesInputsAndEarlierOutputOnConflict(t *testing.T) {
	t.Parallel()
	outRoot := t.TempDir()
	packsRoot := filepath.Join(outRoot, "config", "packs", "painted-wolf", "security", "host", "detection-packs")

	// Seed inert reviewed sentinel source pack and an unrelated local file.
	sentinelPath := filepath.Join(packsRoot, "reviewed-src", "pack.yaml")
	const sentinelBody = "id: reviewed-src\nsource: reviewed\n"
	writeFile(t, sentinelPath, sentinelBody)

	priorOutPack := filepath.Join(packsRoot, "gen-one", "pack.yaml")
	const priorOutBody = generatedHeader + "id: gen-one\nsource: generated\n# prior-version\n"
	writeFile(t, priorOutPack, priorOutBody)

	unrelatedFile := filepath.Join(packsRoot, "gen-two", "local-notes.txt")
	writeFile(t, filepath.Join(packsRoot, "gen-two", "pack.yaml"), generatedHeader+"id: gen-two\nsource: generated\n")
	writeFile(t, unrelatedFile, "do not delete me\n")

	loaded := syntheticDetectionCatalog(
		detectionpack.Pack{
			ID:     "reviewed-src",
			Source: "reviewed",
			Rules:  []detectionpack.Rule{{Slug: "delete-rule", ID: "rule-1", Title: "Delete"}},
		},
		detectionpack.Pack{
			ID:     "reviewed-src-2",
			Source: "reviewed",
			Rules:  []detectionpack.Rule{{Slug: "delete-rule-2", ID: "rule-2", Title: "Delete 2"}},
		},
	)

	// 1. Late-provider conflict (missing source rule) must fail BEFORE mutating gen-one.
	lateConflict := structuredCloudCatalog{
		Version: 1,
		Providers: []structuredCloudProvider{
			syntheticProvider("p1", "reviewed-src", "gen-one", "delete-rule"),
			syntheticProvider("p2", "reviewed-src-2", "gen-three", "nonexistent-rule"),
		},
	}
	if _, err := generateStructuredCloudPacksWithCatalog(lateConflict, loaded, outRoot); err == nil {
		t.Fatal("expected late-provider rule conflict to fail")
	}
	if got := readText(t, priorOutPack); got != priorOutBody {
		t.Fatalf("earlier output gen-one was mutated on late-provider conflict: got %q", got)
	}
	if got := readText(t, sentinelPath); got != sentinelBody {
		t.Fatalf("reviewed sentinel source pack was mutated: got %q", got)
	}

	// 2. Output colliding with reviewed source pack (exact and case-folded alias) must fail without wiping sentinel.
	for _, badOut := range []string{"reviewed-src", "REVIEWED-SRC", "../escape"} {
		cat := structuredCloudCatalog{
			Version: 1,
			Providers: []structuredCloudProvider{
				syntheticProvider("p1", "reviewed-src", "gen-one", "delete-rule"),
				syntheticProvider("p2", "reviewed-src-2", badOut, "delete-rule-2"),
			},
		}
		if _, err := generateStructuredCloudPacksWithCatalog(cat, loaded, outRoot); err == nil {
			t.Fatalf("expected collision/escape output %q to fail", badOut)
		}
		if got := readText(t, sentinelPath); got != sentinelBody {
			t.Fatalf("reviewed sentinel source pack damaged after %q check", badOut)
		}
		if got := readText(t, priorOutPack); got != priorOutBody {
			t.Fatalf("earlier output gen-one damaged after %q check", badOut)
		}
	}

	// 3. Unrelated local file inside existing generated output dir must be refused and preserved (both
	// write and preflight/check).
	withUnrelated := structuredCloudCatalog{
		Version: 1,
		Providers: []structuredCloudProvider{
			syntheticProvider("p1", "reviewed-src", "gen-one", "delete-rule"),
			syntheticProvider("p2", "reviewed-src-2", "gen-two", "delete-rule-2"),
		},
	}
	if err := preflightStructuredCloudDestinations(withUnrelated, loaded, outRoot); err == nil {
		t.Fatal("expected preflight (used by --check and write) to refuse unrelated local file in gen-two")
	}
	if _, err := generateStructuredCloudPacksWithCatalog(withUnrelated, loaded, outRoot); err == nil {
		t.Fatal("expected generation to refuse unrelated local file in gen-two")
	}
	if got := readText(t, unrelatedFile); got != "do not delete me\n" {
		t.Fatalf("unrelated local file was not preserved: got %q", got)
	}
	if got := readText(t, priorOutPack); got != priorOutBody {
		t.Fatalf("earlier output gen-one was mutated when gen-two failed preflight")
	}

	// 4. Case-folded alias between two providers must be rejected before any write.
	aliasCat := structuredCloudCatalog{
		Version: 1,
		Providers: []structuredCloudProvider{
			syntheticProvider("p1", "reviewed-src", "gen-alpha", "delete-rule"),
			syntheticProvider("p2", "reviewed-src-2", "GEN-ALPHA", "delete-rule-2"),
		},
	}
	if _, err := generateStructuredCloudPacksWithCatalog(aliasCat, loaded, outRoot); err == nil {
		t.Fatal("expected case-folded duplicate output pack alias to fail")
	}
	if _, err := os.Stat(filepath.Join(packsRoot, "gen-alpha")); !os.IsNotExist(err) {
		t.Fatalf("gen-alpha should not have been created on alias failure")
	}

	// 4b. Extra copied file inside owned output dir carrying generatedHeader must still be refused and preserved.
	copiedGenerated := filepath.Join(packsRoot, "gen-one", "rules", "copied-extra.yml")
	copiedBody := generatedHeader + "slug: copied-extra\n"
	writeFile(t, copiedGenerated, copiedBody)
	cleanCat := structuredCloudCatalog{
		Version: 1,
		Providers: []structuredCloudProvider{
			syntheticProvider("p1", "reviewed-src", "gen-one", "delete-rule"),
		},
	}
	if err := preflightStructuredCloudDestinations(cleanCat, loaded, outRoot); err == nil {
		t.Fatal("expected preflight to refuse extra copied rule file even with generated header")
	}
	if _, err := generateStructuredCloudPacksWithCatalog(cleanCat, loaded, outRoot); err == nil {
		t.Fatal("expected generation to refuse extra copied rule file even with generated header")
	}
	if got := readText(t, copiedGenerated); got != copiedBody {
		t.Fatalf("extra copied rule file was mutated: got %q", got)
	}
	if err := os.Remove(copiedGenerated); err != nil {
		t.Fatalf("remove copied extra file: %v", err)
	}

	// 5. Positive control: clean generation replaces owned gen-one via staging while preserving sentinel.
	results, err := generateStructuredCloudPacksWithCatalog(cleanCat, loaded, outRoot)
	if err != nil {
		t.Fatalf("clean generation failed: %v", err)
	}
	if len(results) != 1 || results[0].PackID != "gen-one" {
		t.Fatalf("unexpected generation results: %+v", results)
	}
	if got := readText(t, sentinelPath); got != sentinelBody {
		t.Fatalf("reviewed sentinel source pack changed during clean generation")
	}
}

func TestStructuredCloudPackRollbackFailureSurfacesBackupPath(t *testing.T) {
	outRoot := t.TempDir()
	packsRoot := filepath.Join(outRoot, "config", "packs", "painted-wolf", "security", "host", "detection-packs")
	packDir := filepath.Join(packsRoot, "gen-rollback")
	priorBody := generatedHeader + "id: gen-rollback\nsource: generated\n"
	writeFile(t, filepath.Join(packDir, "pack.yaml"), priorBody)

	publishErr := errors.New("simulated publish rename failure")
	restoreErr := errors.New("simulated restore rename failure")
	var capturedBackup string
	rename := func(oldPath, newPath string) error {
		if oldPath == packDir {
			capturedBackup = newPath
			return os.Rename(oldPath, newPath)
		}
		if newPath == packDir && oldPath != capturedBackup {
			return publishErr
		}
		if oldPath == capturedBackup && newPath == packDir {
			return restoreErr
		}
		return os.Rename(oldPath, newPath)
	}

	plan := plannedStructuredCloudPack{
		provider: structuredCloudProvider{ID: "p-rb", OutputPack: "gen-rollback"},
		packDir:  packDir,
		files:    map[string]string{"pack.yaml": generatedHeader + "id: gen-rollback\nsource: generated\nversion: 2\n"},
	}
	err := writePlannedStructuredCloudPack(plan, rename, os.RemoveAll)
	if err == nil {
		t.Fatal("expected writePlannedStructuredCloudPack to fail when publish and restore both fail")
	}
	if !errors.Is(err, publishErr) || !errors.Is(err, restoreErr) {
		t.Fatalf("error = %v, want both publishErr and restoreErr", err)
	}
	if capturedBackup == "" || !strings.Contains(err.Error(), capturedBackup) {
		t.Fatalf("error %q did not surface backup path %q", err.Error(), capturedBackup)
	}
	if got := readText(t, filepath.Join(capturedBackup, "pack.yaml")); got != priorBody {
		t.Fatalf("backup pack.yaml = %q, want %q", got, priorBody)
	}
}

func TestStructuredCloudPackPreservesFileAddedBetweenPlanAndPublish(t *testing.T) {
	t.Parallel()
	outRoot := t.TempDir()
	packsRoot := filepath.Join(outRoot, "config", "packs", "painted-wolf", "security", "host", "detection-packs")
	packDir := filepath.Join(packsRoot, "gen-preserve")

	loaded := syntheticDetectionCatalog(
		detectionpack.Pack{
			ID:     "reviewed-src",
			Source: "reviewed",
			Rules:  []detectionpack.Rule{{Slug: "delete-rule", ID: "rule-1", Title: "Delete"}},
		},
	)

	p1 := syntheticProvider("p1", "reviewed-src", "gen-preserve", "delete-rule")
	p1.Description = "First generation description."
	if _, err := generateStructuredCloudPacksWithCatalog(structuredCloudCatalog{Version: 1, Providers: []structuredCloudProvider{p1}}, loaded, outRoot); err != nil {
		t.Fatalf("initial generation failed: %v", err)
	}

	p2 := syntheticProvider("p1", "reviewed-src", "gen-preserve", "delete-rule")
	p2.Description = "Second generation description."
	planned, err := planStructuredCloudPacks(structuredCloudCatalog{Version: 1, Providers: []structuredCloudProvider{p2}}, loaded, outRoot)
	if err != nil {
		t.Fatalf("plan second generation failed: %v", err)
	}
	if len(planned) != 1 {
		t.Fatalf("planned count = %d, want 1", len(planned))
	}

	const lateBody = "saved between plan and publish\n"
	writeFile(t, filepath.Join(packDir, "late-notes.txt"), lateBody)

	err = writePlannedStructuredCloudPack(planned[0], os.Rename, os.RemoveAll)
	if err == nil {
		t.Fatal("expected publish to report kept previous folder when an unexpected file was added after plan")
	}

	entries, readErr := os.ReadDir(packsRoot)
	if readErr != nil {
		t.Fatalf("read packs root: %v", readErr)
	}
	var keptDirs []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".staging-gen-preserve-") && strings.HasSuffix(entry.Name(), ".prev") {
			keptDirs = append(keptDirs, filepath.Join(packsRoot, entry.Name()))
		}
	}
	if len(keptDirs) != 1 {
		t.Fatalf("kept backup dirs = %v, want 1 preserved backup directory", keptDirs)
	}
	keptDir := keptDirs[0]
	if !strings.Contains(err.Error(), keptDir) {
		t.Fatalf("error %q did not report kept backup folder path %q", err.Error(), keptDir)
	}
	if got := readText(t, filepath.Join(keptDir, "late-notes.txt")); got != lateBody {
		t.Fatalf("preserved late-notes.txt = %q, want %q", got, lateBody)
	}
	if got := readText(t, filepath.Join(packDir, "pack.yaml")); !strings.Contains(got, "Second generation description.") {
		t.Fatalf("published pack.yaml did not contain second generation bytes: %q", got)
	}
}

func TestStructuredCloudPackReplacesUnchangedFolderWithNewBytes(t *testing.T) {
	t.Parallel()
	outRoot := t.TempDir()
	packsRoot := filepath.Join(outRoot, "config", "packs", "painted-wolf", "security", "host", "detection-packs")
	packDir := filepath.Join(packsRoot, "gen-control")

	loaded := syntheticDetectionCatalog(
		detectionpack.Pack{
			ID:     "reviewed-src",
			Source: "reviewed",
			Rules:  []detectionpack.Rule{{Slug: "delete-rule", ID: "rule-1", Title: "Delete"}},
		},
	)

	p1 := syntheticProvider("p1", "reviewed-src", "gen-control", "delete-rule")
	p1.Description = "First generation payload."
	if _, err := generateStructuredCloudPacksWithCatalog(structuredCloudCatalog{Version: 1, Providers: []structuredCloudProvider{p1}}, loaded, outRoot); err != nil {
		t.Fatalf("first generation failed: %v", err)
	}
	if got := readText(t, filepath.Join(packDir, "pack.yaml")); !strings.Contains(got, "First generation payload.") {
		t.Fatalf("first generation pack.yaml = %q, want first payload", got)
	}

	p2 := syntheticProvider("p1", "reviewed-src", "gen-control", "delete-rule")
	p2.Description = "Second generation payload."
	if _, err := generateStructuredCloudPacksWithCatalog(structuredCloudCatalog{Version: 1, Providers: []structuredCloudProvider{p2}}, loaded, outRoot); err != nil {
		t.Fatalf("second generation failed: %v", err)
	}
	got := readText(t, filepath.Join(packDir, "pack.yaml"))
	if !strings.Contains(got, "Second generation payload.") || strings.Contains(got, "First generation payload.") {
		t.Fatalf("second generation pack.yaml = %q, want only second generation payload", got)
	}

	entries, readErr := os.ReadDir(packsRoot)
	if readErr != nil {
		t.Fatalf("read packs root: %v", readErr)
	}
	if len(entries) != 1 || entries[0].Name() != "gen-control" {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("unexpected entries in packs root after clean replacement: %v", names)
	}
}

func TestStructuredCloudPackReportsBackupRemovalFailureAfterPublish(t *testing.T) {
	packDir := filepath.Join(t.TempDir(), "gen-cleanup")
	const prior = generatedHeader + "id: gen-cleanup\nsource: generated\nversion: 1\n"
	const next = generatedHeader + "id: gen-cleanup\nsource: generated\nversion: 2\n"
	writeFile(t, filepath.Join(packDir, "pack.yaml"), prior)

	var backup string
	removeBackup := func(path string) error {
		backup = path
		return os.ErrPermission
	}

	err := writePlannedStructuredCloudPack(plannedStructuredCloudPack{
		provider: structuredCloudProvider{ID: "cleanup", OutputPack: "gen-cleanup"},
		packDir:  packDir,
		files:    map[string]string{"pack.yaml": next},
	}, os.Rename, removeBackup)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("backup cleanup returned %v, want the removal error", err)
	}
	if backup == "" || !strings.Contains(err.Error(), backup) {
		t.Fatalf("cleanup error %q did not identify backup %q", err, backup)
	}
	if got := readText(t, filepath.Join(backup, "pack.yaml")); got != prior {
		t.Fatalf("remaining backup = %q, want %q", got, prior)
	}
	if got := readText(t, filepath.Join(packDir, "pack.yaml")); got != next {
		t.Fatalf("published pack = %q, want %q", got, next)
	}
}
