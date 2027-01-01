package sourceledger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func openExplicitOutsideWindow(t *testing.T, store *Store, ctx context.Context, root string, outside ...string) *OpenCommandWindow {
	t.Helper()
	specs := make([]OutsideRootSpec, 0, len(outside))
	for _, path := range outside {
		specs = append(specs, OutsideRootSpec{Path: path, Explicit: true})
	}
	window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root), Outside: specs, SessionID: "s1", Turn: 3,
		ToolCallID: "call-1", ToolName: "command", CommandLine: "make install",
	})
	testutil.FailErr(t, "open explicit command window", err)
	return window
}

func walkEffectCounts(walk WalkResult) map[string]int {
	got := map[string]int{}
	for _, file := range walk.Files {
		for _, eff := range file.Effects {
			got[eff.Path]++
		}
	}
	return got
}

func walkAllEffects(walk WalkResult) []Effect {
	var out []Effect
	for _, file := range walk.Files {
		out = append(out, file.Effects...)
	}
	return out
}

func TestExplicitDataSubfolderRecordsInScopeAndIgnoresAmbientSibling(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })

	base := filepath.Join(home, "outside-base")
	target := filepath.Join(base, "target-proj")
	sibling := filepath.Join(base, "unrelated-sibling")
	testutil.FailErr(t, "mkdir target", os.MkdirAll(target, 0o700))
	testutil.FailErr(t, "mkdir sibling", os.MkdirAll(sibling, 0o700))

	window := openExplicitOutsideWindow(t, store, ctx, root, target)
	logLines := strings.Repeat("log line payload\n", 3313)
	logPath := filepath.Join(target, "run.log")
	sidePath := filepath.Join(target, "summary.txt")
	siblingPath := filepath.Join(sibling, "noise.txt")

	testutil.FailErr(t, "write 3313-line log", os.WriteFile(logPath, []byte(logLines), 0o600))
	testutil.FailErr(t, "write incidental file", os.WriteFile(sidePath, []byte("incidental\n"), 0o600))
	testutil.FailErr(t, "write ambient sibling", os.WriteFile(siblingPath, []byte("ambient noise\n"), 0o600))
	closeAndSettle(t, ctx, window)

	effects := effectsByPath(sessionWalk(t, store, ctx))
	if _, ok := effects[outsideRel(t, logPath)]; !ok {
		t.Fatalf("expected 3313-line log recorded, effects = %+v", effects)
	}
	if _, ok := effects[outsideRel(t, sidePath)]; !ok {
		t.Fatalf("expected incidental file recorded, effects = %+v", effects)
	}
	if _, ok := effects[outsideRel(t, siblingPath)]; ok {
		t.Fatalf("ambient sibling leaked into source history: %+v", effects)
	}
	refs, err := store.queries.ListSourceChatFiles(ctx, "s1")
	testutil.FailErr(t, "list chat references", err)
	if len(refs) != 2 {
		t.Fatalf("chat references = %+v, want exactly 2 in-scope files", refs)
	}
}

func TestOverlappingOutsideRootsBothJoinOrders(t *testing.T) {
	for _, order := range []string{"parent_first", "child_first"} {
		t.Run(order, func(t *testing.T) {
			store, ctx, root := openLedgerOnDisk(t)
			insertChat(t, store, ctx, "s1", "")
			parent := outsideDir(t)
			dataDir := filepath.Join(parent, "data")
			target := filepath.Join(dataDir, "my-project")
			sibling := filepath.Join(dataDir, "ambient-sibling")
			testutil.FailErr(t, "mkdir target", os.MkdirAll(target, 0o700))
			testutil.FailErr(t, "mkdir sibling", os.MkdirAll(sibling, 0o700))

			parentSpec := OutsideRootSpec{Path: parent, Omit: []string{dataDir}}
			childSpec := OutsideRootSpec{Path: target, Explicit: true}

			var first, second []OutsideRootSpec
			if order == "parent_first" {
				first, second = []OutsideRootSpec{parentSpec}, []OutsideRootSpec{childSpec}
			} else {
				first, second = []OutsideRootSpec{childSpec}, []OutsideRootSpec{parentSpec}
			}

			window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
				ProjectID: "p1", Roots: onDiskRoots(root), Outside: first, SessionID: "s1", Turn: 3,
				ToolCallID: "call-" + order, ToolName: "command", CommandLine: "run",
			})
			testutil.FailErr(t, "open window", err)
			testutil.FailErr(t, "join second root", window.AddOutsideRoots(ctx, second))

			parentFile := filepath.Join(parent, "top.txt")
			targetFile := filepath.Join(target, "out.txt")
			siblingFile := filepath.Join(sibling, "noise.txt")
			testutil.FailErr(t, "write parent file", os.WriteFile(parentFile, []byte("top\n"), 0o600))
			testutil.FailErr(t, "write target file", os.WriteFile(targetFile, []byte("out\n"), 0o600))
			testutil.FailErr(t, "write sibling file", os.WriteFile(siblingFile, []byte("noise\n"), 0o600))
			closeAndSettle(t, ctx, window)

			got := walkEffectCounts(sessionWalk(t, store, ctx))
			if got[outsideRel(t, parentFile)] != 1 {
				t.Fatalf("parent file count = %d, want 1 (all=%v)", got[outsideRel(t, parentFile)], got)
			}
			if got[outsideRel(t, targetFile)] != 1 {
				t.Fatalf("target file count = %d, want 1 (all=%v)", got[outsideRel(t, targetFile)], got)
			}
			if got[outsideRel(t, siblingFile)] != 0 {
				t.Fatalf("omitted ambient sibling leaked into history: %v", got)
			}
		})
	}
}

func TestExactFileOutsideObservationNeverSnapshotsParent(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	fault := installSnapshots(store, &faultySnapshots{})
	dir := outsideDir(t)
	sibling := filepath.Join(dir, "unrelated.txt")
	target := filepath.Join(dir, "exact.log")
	testutil.FailErr(t, "write unrelated", os.WriteFile(sibling, []byte("untouched\n"), 0o600))

	// Absent-at-start exact file created during command -> recorded, parent never snapshotted.
	window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root),
		Outside:   []OutsideRootSpec{{Path: target, ExactFile: true, Explicit: true}},
		SessionID: "s1", Turn: 1, ToolCallID: "call-create", ToolName: "command", CommandLine: "write",
	})
	testutil.FailErr(t, "open create window", err)
	testutil.FailErr(t, "create exact file", os.WriteFile(target, []byte("created\n"), 0o600))
	testutil.FailErr(t, "modify unrelated sibling", os.WriteFile(sibling, []byte("changed\n"), 0o600))
	closeAndSettle(t, ctx, window)

	if fault.captures() != 0 {
		t.Fatalf("exact-file observation triggered %d parent directory snapshots, want 0", fault.captures())
	}
	effs := walkAllEffects(sessionWalk(t, store, ctx))
	if len(effs) != 1 || effs[0].Path != outsideRel(t, target) || effs[0].Op != api.SourceChangeOpCreate {
		t.Fatalf("effects after create = %+v, want 1 create for %s", effs, target)
	}

	// Untouched exact file -> records nothing new.
	window2, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root),
		Outside:   []OutsideRootSpec{{Path: target, ExactFile: true, Explicit: true}},
		SessionID: "s1", Turn: 2, ToolCallID: "call-noop", ToolName: "command", CommandLine: "noop",
	})
	testutil.FailErr(t, "open noop window", err)
	closeAndSettle(t, ctx, window2)
	if effs2 := walkAllEffects(sessionWalk(t, store, ctx)); len(effs2) != 1 {
		t.Fatalf("untouched exact file created extra event: %+v", effs2)
	}

	// Symlink swap during command -> fails closed with coverage gap, no bogus event.
	outsideSecret := filepath.Join(outsideDir(t), "secret.txt")
	testutil.FailErr(t, "write secret", os.WriteFile(outsideSecret, []byte("secret\n"), 0o600))
	window3, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root),
		Outside:   []OutsideRootSpec{{Path: target, ExactFile: true, Explicit: true}},
		SessionID: "s1", Turn: 3, ToolCallID: "call-symlink", ToolName: "command", CommandLine: "swap",
	})
	testutil.FailErr(t, "open symlink window", err)
	testutil.FailErr(t, "remove target", os.Remove(target))
	testutil.FailErr(t, "symlink target", os.Symlink(outsideSecret, target))
	closeAndSettle(t, ctx, window3)

	if effs3 := walkAllEffects(sessionWalk(t, store, ctx)); len(effs3) != 1 {
		t.Fatalf("symlink swap recorded unexpected event: %+v", effs3)
	}
}

func TestAbsentDirectoryTargetCreatedDuringCommand(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	base := outsideDir(t)
	newDir := filepath.Join(base, "created-dir")

	// Still absent at close -> no gap, no events.
	window1 := openExplicitOutsideWindow(t, store, ctx, root, newDir)
	closeAndSettle(t, ctx, window1)
	if effs := walkAllEffects(sessionWalk(t, store, ctx)); len(effs) != 0 {
		t.Fatalf("still-absent dir recorded events: %+v", effs)
	}

	// Created with a file during command -> file recorded once.
	window2 := openExplicitOutsideWindow(t, store, ctx, root, newDir)
	testutil.FailErr(t, "mkdir newDir", os.MkdirAll(newDir, 0o700))
	createdFile := filepath.Join(newDir, "report.txt")
	testutil.FailErr(t, "write report", os.WriteFile(createdFile, []byte("hello\n"), 0o600))
	closeAndSettle(t, ctx, window2)

	effs := walkAllEffects(sessionWalk(t, store, ctx))
	if len(effs) != 1 || effs[0].Path != outsideRel(t, createdFile) || effs[0].Op != api.SourceChangeOpCreate {
		t.Fatalf("effects after absent dir creation = %+v, want 1 create for %s", effs, createdFile)
	}
}

func TestProtectedDescendantExcludedAndSameBasenameElsewhereRecorded(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "cfg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	xdgCache := filepath.Join(home, "cfg-cache")
	t.Setenv("XDG_CACHE_HOME", xdgCache)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg-config"))
	t.Setenv("APPDATA", filepath.Join(home, "cfg-config"))
	userConfigDir, err := os.UserConfigDir()
	testutil.FailErr(t, "user config dir", err)

	protectedVault := filepath.Join(home, "vault-root", "secrets")
	overlayDir := t.TempDir()
	overlayYAML := "version: 1\nlocations:\n  - id: synthetic-vault\n    title: Synthetic vault\n    mode: any\n    protected: true\n    paths: [" + protectedVault + "]\n"
	testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "paths.yaml"), []byte(overlayYAML), 0o600))
	cat, err := sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.Dir(overlayDir))
	testutil.FailErr(t, "load sensitivepath", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })

	// Targeted user config go dir contains narrow excluded residual state go/telemetry,
	// and OS cache convention holds package stores such as pnpm/store.
	goDir := filepath.Join(userConfigDir, "go")
	goTelemetry := filepath.Join(goDir, "telemetry")
	testutil.FailErr(t, "mkdir go/telemetry", os.MkdirAll(goTelemetry, 0o700))
	pnpmStore := filepath.Join(xdgCache, "pnpm", "store")
	testutil.FailErr(t, "mkdir pnpm/store", os.MkdirAll(pnpmStore, 0o700))

	// Targeted ordinary dir contains user-owned subdirs sharing basenames with protected roots.
	myProj := filepath.Join(home, "work-ordinary", "target-proj")
	testutil.FailErr(t, "mkdir target/secrets", os.MkdirAll(filepath.Join(myProj, "secrets"), 0o700))
	testutil.FailErr(t, "mkdir target/keyrings", os.MkdirAll(filepath.Join(myProj, "keyrings"), 0o700))

	// Authoritative protected catalog path must never be captured.
	testutil.FailErr(t, "mkdir protected vault", os.MkdirAll(protectedVault, 0o700))

	window := openExplicitOutsideWindow(t, store, ctx, root, goDir, xdgCache, myProj, protectedVault)
	telemetrySecret := filepath.Join(goTelemetry, "counter.bin")
	goNote := filepath.Join(goDir, "state.txt")
	storeSecret := filepath.Join(pnpmStore, "pkg-cache.bin")
	userSecretsNote := filepath.Join(myProj, "secrets", "note.txt")
	userKeyringNote := filepath.Join(myProj, "keyrings", "note.txt")
	vaultSecret := filepath.Join(protectedVault, "token.dat")

	testutil.FailErr(t, "write telemetry counter", os.WriteFile(telemetrySecret, []byte("counter-bytes"), 0o600))
	testutil.FailErr(t, "write go note", os.WriteFile(goNote, []byte("ok"), 0o600))
	testutil.FailErr(t, "write store secret", os.WriteFile(storeSecret, []byte("cache-bytes"), 0o600))
	testutil.FailErr(t, "write user secrets note", os.WriteFile(userSecretsNote, []byte("user-secrets"), 0o600))
	testutil.FailErr(t, "write user keyring note", os.WriteFile(userKeyringNote, []byte("user-keyring"), 0o600))
	testutil.FailErr(t, "write vault secret", os.WriteFile(vaultSecret, []byte("vault-token"), 0o600))
	closeAndSettle(t, ctx, window)

	got := walkEffectCounts(sessionWalk(t, store, ctx))
	if got[outsideRel(t, telemetrySecret)] != 0 {
		t.Fatalf("protected residual toolchain file entered history: %v", got)
	}
	if got[outsideRel(t, storeSecret)] != 0 {
		t.Fatalf("protected package store file entered history: %v", got)
	}
	if got[outsideRel(t, vaultSecret)] != 0 {
		t.Fatalf("protected catalog path file entered history: %v", got)
	}
	for _, wantPath := range []string{goNote, userSecretsNote, userKeyringNote} {
		if got[outsideRel(t, wantPath)] != 1 {
			t.Fatalf("expected %s recorded once, got effects = %v", wantPath, got)
		}
	}
}

func TestRuntimePolicyAndPlatformRootPropagation(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "s1", "")
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "runtime-xdg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	overlayDir := t.TempDir()

	protectedA := filepath.Join(xdgData, "vault-a")
	protectedB := filepath.Join(xdgData, "vault-b")
	siblingWithSameName := filepath.Join(xdgData, "user-app", "vault-b")
	for _, dir := range []string{protectedA, protectedB, siblingWithSameName} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}

	writeOverlay := func(path string) {
		yaml := "version: 1\nlocations:\n  - id: synthetic-vault\n    title: Synthetic vault\n    mode: any\n    protected: true\n    paths: [" + path + "]\n"
		testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "paths.yaml"), []byte(yaml), 0o600))
		cat, err := sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.Dir(overlayDir))
		testutil.FailErr(t, "reload sensitivepath", err)
		release := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
		t.Cleanup(func() { _ = release(context.Background()) })
	}
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(nil)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })

	// Phase 1: vault-a is protected via overlay; vault-b and user-app/vault-b are eligible.
	writeOverlay(protectedA)
	p1 := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{})
	if p1.Decide(protectedA).Allowed {
		t.Fatal("vault-a must be excluded while protected by overlay")
	}
	if !p1.Decide(protectedB).Allowed || !p1.Decide(siblingWithSameName).Allowed {
		t.Fatal("unprotected vault-b and same-named sibling must be eligible")
	}
	w1 := openExplicitOutsideWindow(t, store, ctx, root, protectedA, protectedB)
	fileA1 := filepath.Join(protectedA, "secret1.txt")
	fileB1 := filepath.Join(protectedB, "ok1.txt")
	testutil.FailErr(t, "write A1", os.WriteFile(fileA1, []byte("s1"), 0o600))
	testutil.FailErr(t, "write B1", os.WriteFile(fileB1, []byte("b1"), 0o600))
	closeAndSettle(t, ctx, w1)

	got1 := walkEffectCounts(sessionWalk(t, store, ctx))
	if got1[outsideRel(t, fileA1)] != 0 || got1[outsideRel(t, fileB1)] != 1 {
		t.Fatalf("phase 1 effects = %v, want A1=0 and B1=1", got1)
	}

	// Phase 2: swap overlay to protect vault-b instead of vault-a.
	// Formerly protected vault-a now follows remaining rules; vault-b is excluded;
	// user-app/vault-b (same basename under a different parent) stays unaffected.
	writeOverlay(protectedB)
	p2 := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{})
	if !p2.Decide(protectedA).Allowed {
		t.Fatal("formerly protected vault-a must become eligible after overlay update")
	}
	if p2.Decide(protectedB).Allowed {
		t.Fatal("newly protected vault-b must be excluded after overlay update")
	}
	if !p2.Decide(siblingWithSameName).Allowed {
		t.Fatal("same-named sibling under user-app must stay unaffected")
	}
	w2 := openExplicitOutsideWindow(t, store, ctx, root, protectedA, protectedB, siblingWithSameName)
	fileA2 := filepath.Join(protectedA, "now-allowed.txt")
	fileB2 := filepath.Join(protectedB, "now-blocked.txt")
	fileSib := filepath.Join(siblingWithSameName, "note.txt")
	testutil.FailErr(t, "write A2", os.WriteFile(fileA2, []byte("a2"), 0o600))
	testutil.FailErr(t, "write B2", os.WriteFile(fileB2, []byte("b2"), 0o600))
	testutil.FailErr(t, "write sibling", os.WriteFile(fileSib, []byte("sib"), 0o600))
	closeAndSettle(t, ctx, w2)

	got2 := walkEffectCounts(sessionWalk(t, store, ctx))
	if got2[outsideRel(t, fileA2)] != 1 || got2[outsideRel(t, fileB2)] != 0 || got2[outsideRel(t, fileSib)] != 1 {
		t.Fatalf("phase 2 effects = %v, want A2=1 B2=0 sibling=1", got2)
	}

	// Phase 3: varying XDG_CACHE_HOME to overlap a folder excludes it at runtime;
	// missing protection policy fails closed uniformly for every outside folder.
	t.Setenv("XDG_CACHE_HOME", protectedA)
	p3 := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{})
	if p3.Decide(protectedA).Allowed {
		t.Fatal("folder overlapping runtime XDG_CACHE_HOME must be excluded")
	}

	release := sourcescope.RegisterProtectedObservationPathsSource(nil)
	t.Cleanup(func() { _ = release(context.Background()) })
	w3 := openExplicitOutsideWindow(t, store, ctx, root, siblingWithSameName)
	fileBlocked := filepath.Join(siblingWithSameName, "missing-policy.txt")
	testutil.FailErr(t, "write blocked", os.WriteFile(fileBlocked, []byte("blocked"), 0o600))
	closeAndSettle(t, ctx, w3)
	if got3 := walkEffectCounts(sessionWalk(t, store, ctx)); got3[outsideRel(t, fileBlocked)] != 0 {
		t.Fatalf("command window did not fail closed without policy: %v", got3)
	}
}

func TestAbsentFolderAndExactFileRejectAncestorReplacement(t *testing.T) {
	t.Run("absent_folder_ancestor_replaced", func(t *testing.T) {
		store, ctx, root := openLedgerOnDisk(t)
		insertChat(t, store, ctx, "s1", "")
		outside := outsideRoot(t, store, ctx)
		fault := installSnapshots(store, &faultySnapshots{})
		base := outsideDir(t)
		anchor := filepath.Join(base, "anchor")
		testutil.FailErr(t, "mkdir anchor", os.MkdirAll(anchor, 0o700))
		target := filepath.Join(anchor, "nested", "target")

		window := openExplicitOutsideWindow(t, store, ctx, root, target)
		testutil.FailErr(t, "rename anchor", os.Rename(anchor, filepath.Join(base, "anchor-old")))
		testutil.FailErr(t, "recreate anchor and target", os.MkdirAll(target, 0o700))
		injected := filepath.Join(target, "injected.txt")
		testutil.FailErr(t, "write injected", os.WriteFile(injected, []byte("injected\n"), 0o600))
		closeAndSettle(t, ctx, window)

		if fault.captures() != 0 {
			t.Fatalf("replaced-ancestor absent folder triggered %d snapshots, want 0", fault.captures())
		}
		if effs := walkAllEffects(sessionWalk(t, store, ctx)); len(effs) != 0 {
			t.Fatalf("replaced-ancestor absent folder recorded events: %+v", effs)
		}
		coverage := storedCoverage(t, store, ctx, window.ID)
		if got := coverage[outsideKey(outside, outsideRel(t, target))]; got.State != api.SourceWindowCoverageNotObserved || got.Reason != api.SourceWindowGapIoError {
			t.Fatalf("coverage = %+v, want not_observed/io_error", coverage)
		}
	})

	t.Run("absent_parent_exact_file_ancestor_replaced", func(t *testing.T) {
		store, ctx, root := openLedgerOnDisk(t)
		insertChat(t, store, ctx, "s1", "")
		outside := outsideRoot(t, store, ctx)
		base := outsideDir(t)
		anchor := filepath.Join(base, "anchor")
		testutil.FailErr(t, "mkdir anchor", os.MkdirAll(anchor, 0o700))
		exactFile := filepath.Join(anchor, "missing-parent", "out.log")

		window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
			ProjectID: "p1", Roots: onDiskRoots(root),
			Outside:   []OutsideRootSpec{{Path: exactFile, ExactFile: true, Explicit: true}},
			SessionID: "s1", Turn: 1, ToolCallID: "call-exact-replace", ToolName: "command", CommandLine: "swap",
		})
		testutil.FailErr(t, "open exact window", err)
		testutil.FailErr(t, "rename anchor", os.Rename(anchor, filepath.Join(base, "anchor-old")))
		testutil.FailErr(t, "recreate anchor and parent", os.MkdirAll(filepath.Dir(exactFile), 0o700))
		testutil.FailErr(t, "write exact file", os.WriteFile(exactFile, []byte("injected\n"), 0o600))
		closeAndSettle(t, ctx, window)

		if effs := walkAllEffects(sessionWalk(t, store, ctx)); len(effs) != 0 {
			t.Fatalf("replaced-ancestor exact file recorded events: %+v", effs)
		}
		coverage := storedCoverage(t, store, ctx, window.ID)
		if got := coverage[outsideKey(outside, outsideRel(t, exactFile))]; got.State != api.SourceWindowCoverageNotObserved || got.Reason != api.SourceWindowGapIoError {
			t.Fatalf("coverage = %+v, want not_observed/io_error", coverage)
		}
	})
}

func sha256Hex(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func assertBlobAbsent(t *testing.T, store *Store, ctx context.Context, payload string) {
	t.Helper()
	digest := sha256Hex(payload)
	var count int
	testutil.FailErr(t, "query source_versions for protected digest", store.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM source_versions WHERE content_sha256 = ?`, digest).Scan(&count))
	if count != 0 {
		t.Fatalf("protected digest %s retained in source_versions (%d rows)", digest, count)
	}
	if _, err := store.queries.GetSourceBlobObject(ctx, digest); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("protected digest %s retained in source_blob_objects (err=%v)", digest, err)
	}
	rel, err := sourceblob.RelPath(digest)
	testutil.FailErr(t, "path of protected digest", err)
	exists, err := store.Content.Exists(rel)
	testutil.FailErr(t, "check protected digest in blob store", err)
	if exists {
		t.Fatalf("protected digest %s retained as physical blob object", digest)
	}
}

func TestMidCommandPolicyChangeProtectsRootWithZeroSnapshotOrBlobRetention(t *testing.T) {
	setupOverlay := func(t *testing.T, overlayDir string, protectedPath string) {
		t.Helper()
		yaml := "version: 1\nlocations:\n  - id: dynamic-vault\n    title: Dynamic vault\n    mode: any\n    protected: true\n    paths: [" + protectedPath + "]\n"
		testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "paths.yaml"), []byte(yaml), 0o600))
		cat, err := sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.Dir(overlayDir))
		testutil.FailErr(t, "reload sensitivepath", err)
		release := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
		t.Cleanup(func() { _ = release(context.Background()) })
	}

	t.Run("existing_folder_protected_mid_command", func(t *testing.T) {
		store, ctx, root := openLedgerOnDisk(t)
		insertChat(t, store, ctx, "s1", "")
		outside := outsideRoot(t, store, ctx)
		home := fspath.CanonicalPath(t.TempDir())
		t.Setenv("HOME", home)
		xdgData := filepath.Join(home, "xdg-data")
		t.Setenv("XDG_DATA_HOME", xdgData)
		overlayDir := t.TempDir()
		releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(nil)
		t.Cleanup(func() { _ = releaseProtected(context.Background()) })

		target := filepath.Join(xdgData, "my-project")
		otherProtected := filepath.Join(xdgData, "other-vault")
		testutil.FailErr(t, "mkdir target", os.MkdirAll(target, 0o700))
		setupOverlay(t, overlayDir, otherProtected)

		fault := installSnapshots(store, &faultySnapshots{})
		window := openExplicitOutsideWindow(t, store, ctx, root, target)
		if fault.captures() != 1 {
			t.Fatalf("baseline captures = %d, want 1", fault.captures())
		}
		secretPayload := "MID-COMMAND-PROTECTED-ROOT-SECRET-9911\n"
		testutil.FailErr(t, "write secret", os.WriteFile(filepath.Join(target, "secret.txt"), []byte(secretPayload), 0o600))
		setupOverlay(t, overlayDir, target)
		closeAndSettle(t, ctx, window)

		if fault.captures() != 1 {
			t.Fatalf("mid-command protected root triggered settlement snapshot (captures=%d, want 1)", fault.captures())
		}
		if effs := walkAllEffects(sessionWalk(t, store, ctx)); len(effs) != 0 {
			t.Fatalf("mid-command protected root recorded events: %+v", effs)
		}
		coverage := storedCoverage(t, store, ctx, window.ID)
		if got := coverage[outsideKey(outside, outsideRel(t, target))]; got.State != api.SourceWindowCoverageNotObserved {
			t.Fatalf("coverage = %+v, want not_observed", coverage)
		}
		assertBlobAbsent(t, store, ctx, secretPayload)
	})

	t.Run("absent_folder_protected_mid_command", func(t *testing.T) {
		store, ctx, root := openLedgerOnDisk(t)
		insertChat(t, store, ctx, "s1", "")
		outside := outsideRoot(t, store, ctx)
		home := fspath.CanonicalPath(t.TempDir())
		t.Setenv("HOME", home)
		xdgData := filepath.Join(home, "xdg-data")
		t.Setenv("XDG_DATA_HOME", xdgData)
		overlayDir := t.TempDir()
		releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(nil)
		t.Cleanup(func() { _ = releaseProtected(context.Background()) })

		testutil.FailErr(t, "mkdir xdgData", os.MkdirAll(xdgData, 0o700))
		target := filepath.Join(xdgData, "late-vault")
		setupOverlay(t, overlayDir, filepath.Join(xdgData, "other-vault"))

		fault := installSnapshots(store, &faultySnapshots{})
		window := openExplicitOutsideWindow(t, store, ctx, root, target)
		testutil.FailErr(t, "mkdir target", os.MkdirAll(target, 0o700))
		secretPayload := "MID-COMMAND-ABSENT-ROOT-SECRET-7722\n"
		testutil.FailErr(t, "write secret", os.WriteFile(filepath.Join(target, "secret.txt"), []byte(secretPayload), 0o600))
		setupOverlay(t, overlayDir, target)
		closeAndSettle(t, ctx, window)

		if fault.captures() != 0 {
			t.Fatalf("mid-command protected absent root triggered %d snapshots, want 0", fault.captures())
		}
		if effs := walkAllEffects(sessionWalk(t, store, ctx)); len(effs) != 0 {
			t.Fatalf("mid-command protected absent root recorded events: %+v", effs)
		}
		coverage := storedCoverage(t, store, ctx, window.ID)
		if got := coverage[outsideKey(outside, outsideRel(t, target))]; got.State != api.SourceWindowCoverageNotObserved {
			t.Fatalf("coverage = %+v, want not_observed", coverage)
		}
		assertBlobAbsent(t, store, ctx, secretPayload)
	})

	t.Run("descendant_protected_mid_command_omitted_before_snapshot", func(t *testing.T) {
		store, ctx, root := openLedgerOnDisk(t)
		insertChat(t, store, ctx, "s1", "")
		home := fspath.CanonicalPath(t.TempDir())
		t.Setenv("HOME", home)
		xdgData := filepath.Join(home, "xdg-data")
		t.Setenv("XDG_DATA_HOME", xdgData)
		overlayDir := t.TempDir()
		releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(nil)
		t.Cleanup(func() { _ = releaseProtected(context.Background()) })

		target := filepath.Join(xdgData, "my-project")
		vault := filepath.Join(target, "vault")
		testutil.FailErr(t, "mkdir vault", os.MkdirAll(vault, 0o700))
		setupOverlay(t, overlayDir, filepath.Join(xdgData, "other-vault"))

		window := openExplicitOutsideWindow(t, store, ctx, root, target)
		secretPayload := "MID-COMMAND-DESCENDANT-SECRET-5533\n"
		okFile := filepath.Join(target, "ok.txt")
		secretFile := filepath.Join(vault, "secret.txt")
		testutil.FailErr(t, "write ok", os.WriteFile(okFile, []byte("ok\n"), 0o600))
		testutil.FailErr(t, "write secret", os.WriteFile(secretFile, []byte(secretPayload), 0o600))
		setupOverlay(t, overlayDir, vault)
		closeAndSettle(t, ctx, window)

		got := walkEffectCounts(sessionWalk(t, store, ctx))
		if got[outsideRel(t, okFile)] != 1 {
			t.Fatalf("expected ok.txt recorded once, got %v", got)
		}
		if got[outsideRel(t, secretFile)] != 0 {
			t.Fatalf("mid-command protected descendant recorded: %v", got)
		}
		assertBlobAbsent(t, store, ctx, secretPayload)
	})
}

func TestOutsideOnlyWorkerWindowValidationAndIsolation(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	insertChat(t, store, ctx, "root-chat", "")
	insertChat(t, store, ctx, "worker-chat", "root-chat")
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })

	targetDir := filepath.Join(home, "outside-worker", "worker-proj")
	testutil.FailErr(t, "mkdir targetDir", os.MkdirAll(targetDir, 0o700))
	exactDir := outsideDir(t)
	exactFile := filepath.Join(exactDir, "exact.txt")
	absentDir := filepath.Join(home, "outside-worker", "worker-created")

	// Strict validation: general windows still require roots; outside-only requires no roots and non-empty outside.
	if _, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", ToolName: "command", Outside: []OutsideRootSpec{{Path: targetDir, Explicit: true}},
	}); err == nil {
		t.Fatal("general command window with empty roots must fail")
	}
	if _, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root), OutsideOnly: true, ToolName: "command",
		Outside: []OutsideRootSpec{{Path: targetDir, Explicit: true}},
	}); err == nil {
		t.Fatal("outside-only command window with attached roots must fail")
	}
	if _, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", OutsideOnly: true, ToolName: "command",
	}); err == nil {
		t.Fatal("outside-only command window without outside specs must fail")
	}

	workerWin, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", OutsideOnly: true,
		Outside: []OutsideRootSpec{
			{Path: targetDir, Explicit: true},
			{Path: exactFile, ExactFile: true, Explicit: true},
			{Path: absentDir, Explicit: true},
		},
		SessionID: "worker-chat", JobID: "job-worker-1", Turn: 2,
		ToolCallID: "call-worker", ToolName: "command", CommandLine: "worker run",
	})
	testutil.FailErr(t, "open outside-only worker window", err)

	// While worker outside-only window is open, it must neither claim nor suppress project attribution.
	if attr, _ := store.Commands.attributionWindow("p1", onDiskRoots(root)); attr != nil {
		t.Fatalf("outside-only worker window claimed project attribution: %+v", attr)
	}
	if unclaimed := store.Commands.unclaimedWindows("p1", onDiskRoots(root)); len(unclaimed) != 0 {
		t.Fatalf("outside-only worker window entered unclaimedWindows: %+v", unclaimed)
	}
	projWin, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root), SessionID: "root-chat", Turn: 1,
		ToolCallID: "call-proj", ToolName: "command", CommandLine: "proj run",
	})
	testutil.FailErr(t, "open project window", err)
	if attr, _ := store.Commands.attributionWindow("p1", onDiskRoots(root)); attr == nil || attr.id != projWin.ID {
		t.Fatalf("simultaneous outside-only worker window interfered with project attribution: got %+v, want %s", attr, projWin.ID)
	}

	dirFile := filepath.Join(targetDir, "dir.txt")
	absentFile := filepath.Join(absentDir, "created.txt")
	testutil.FailErr(t, "write dirFile", os.WriteFile(dirFile, []byte("from-worker-dir\n"), 0o600))
	testutil.FailErr(t, "write exactFile", os.WriteFile(exactFile, []byte("from-worker-exact\n"), 0o600))
	testutil.FailErr(t, "mkdir absentDir", os.MkdirAll(absentDir, 0o700))
	testutil.FailErr(t, "write absentFile", os.WriteFile(absentFile, []byte("from-worker-absent\n"), 0o600))
	closeAndSettle(t, ctx, workerWin)
	closeAndSettle(t, ctx, projWin)

	// Verify child session on the command window, owning root chat and job ID on
	// the operation, file ID, and parent root chat location across all 3 paths.
	rows, err := store.sqlDB.QueryContext(ctx,
		`SELECT w.session_id, o.session_id, o.job_id, e.file_id, e.path
		 FROM source_effects e
		 JOIN source_operations o ON o.id = e.operation_id
		 JOIN source_command_windows w ON w.id = o.command_window_id
		 WHERE o.command_window_id = ?`, workerWin.ID)
	testutil.FailErr(t, "query worker window effects", err)
	defer func() { _ = rows.Close() }()
	seen := map[string]string{}
	for rows.Next() {
		var winSessID, opSessID, jobID, fileID, rel string
		testutil.FailErr(t, "scan worker effect", rows.Scan(&winSessID, &opSessID, &jobID, &fileID, &rel))
		if winSessID != "worker-chat" || opSessID != "root-chat" || jobID != "job-worker-1" || fileID == "" {
			t.Fatalf("worker effect (%s): win_session=%q op_session=%q job=%q file_id=%q, want worker-chat/root-chat/job-worker-1/non-empty",
				rel, winSessID, opSessID, jobID, fileID)
		}
		seen[rel] = fileID
	}
	testutil.FailErr(t, "iterate worker effects", rows.Err())
	for _, wantPath := range []string{dirFile, exactFile, absentFile} {
		rel := outsideRel(t, wantPath)
		if seen[rel] == "" {
			t.Fatalf("worker outside-only window missing effect for %s (seen=%v)", rel, seen)
		}
	}

	rootRefs, err := store.queries.ListSourceChatFiles(ctx, "root-chat")
	testutil.FailErr(t, "list root chat files", err)
	if len(rootRefs) != 3 {
		t.Fatalf("root-chat references = %+v, want 3 worker outside files", rootRefs)
	}
	workerRefs, err := store.queries.ListSourceChatFiles(ctx, "worker-chat")
	testutil.FailErr(t, "list worker chat files", err)
	if len(workerRefs) != 0 {
		t.Fatalf("worker-chat must not hold direct chat_files rows: %+v", workerRefs)
	}
}
