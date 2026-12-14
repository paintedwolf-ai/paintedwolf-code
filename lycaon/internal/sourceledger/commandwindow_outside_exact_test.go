package sourceledger

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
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
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	share := filepath.Join(home, ".local", "share")
	target := filepath.Join(share, "my-project")
	sibling := filepath.Join(share, "ambient-sibling")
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

	// 1. Absent-at-start exact file created during command -> recorded, parent never snapshotted.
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

	// 2. Untouched exact file -> records nothing new.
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

	// 3. Symlink swap during command -> fails closed with coverage gap, no bogus event.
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
	share := filepath.Join(home, ".local", "share")

	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	// 1. Targeted ~/.local/share/pnpm contains protected descendant ~/.local/share/pnpm/store.
	pnpmDir := filepath.Join(share, "pnpm")
	pnpmStore := filepath.Join(pnpmDir, "store")
	testutil.FailErr(t, "mkdir pnpm/store", os.MkdirAll(pnpmStore, 0o700))

	// 2. Targeted ~/.local/share/my-project contains user-owned subdirs named pki/ and keyrings/.
	myProj := filepath.Join(share, "my-project")
	testutil.FailErr(t, "mkdir my-project/pki", os.MkdirAll(filepath.Join(myProj, "pki"), 0o700))
	testutil.FailErr(t, "mkdir my-project/keyrings", os.MkdirAll(filepath.Join(myProj, "keyrings"), 0o700))

	// 3. Authoritative protected ~/.local/share/pki must never be captured.
	realPKI := filepath.Join(share, "pki")
	testutil.FailErr(t, "mkdir real pki", os.MkdirAll(realPKI, 0o700))

	window := openExplicitOutsideWindow(t, store, ctx, root, pnpmDir, myProj, realPKI)
	storeSecret := filepath.Join(pnpmStore, "pkg-cache.bin")
	pnpmNote := filepath.Join(pnpmDir, "state.txt")
	userPKINote := filepath.Join(myProj, "pki", "note.txt")
	userKeyringNote := filepath.Join(myProj, "keyrings", "note.txt")
	realPKISecret := filepath.Join(realPKI, "cert9.db")

	testutil.FailErr(t, "write store secret", os.WriteFile(storeSecret, []byte("cache-bytes"), 0o600))
	testutil.FailErr(t, "write pnpm note", os.WriteFile(pnpmNote, []byte("ok"), 0o600))
	testutil.FailErr(t, "write user pki note", os.WriteFile(userPKINote, []byte("user-pki"), 0o600))
	testutil.FailErr(t, "write user keyring note", os.WriteFile(userKeyringNote, []byte("user-keyring"), 0o600))
	testutil.FailErr(t, "write real pki secret", os.WriteFile(realPKISecret, []byte("real-cert"), 0o600))
	closeAndSettle(t, ctx, window)

	got := walkEffectCounts(sessionWalk(t, store, ctx))
	if got[outsideRel(t, storeSecret)] != 0 {
		t.Fatalf("protected package store file entered history: %v", got)
	}
	if got[outsideRel(t, realPKISecret)] != 0 {
		t.Fatalf("protected ~/.local/share/pki file entered history: %v", got)
	}
	for _, wantPath := range []string{pnpmNote, userPKINote, userKeyringNote} {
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
		confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	}
	prev := confine.SetProtectedObservationPathsSource(nil)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prev) })

	// Phase 1: vault-a is protected via overlay; vault-b and user-app/vault-b are eligible.
	writeOverlay(protectedA)
	p1 := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	if p1.Decide(protectedA, true).Allowed {
		t.Fatal("vault-a must be excluded while protected by overlay")
	}
	if !p1.Decide(protectedB, true).Allowed || !p1.Decide(siblingWithSameName, true).Allowed {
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
	p2 := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	if !p2.Decide(protectedA, true).Allowed {
		t.Fatal("formerly protected vault-a must become eligible after overlay update")
	}
	if p2.Decide(protectedB, true).Allowed {
		t.Fatal("newly protected vault-b must be excluded after overlay update")
	}
	if !p2.Decide(siblingWithSameName, true).Allowed {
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
	// implicit (non-explicit) data-subfolder spec and missing policy both fail closed.
	t.Setenv("XDG_CACHE_HOME", protectedA)
	p3 := confine.NewOutsideRecordingPolicy(confine.OutsideRecordingInputs{})
	if p3.Decide(protectedA, true).Allowed {
		t.Fatal("folder overlapping runtime XDG_CACHE_HOME must be excluded")
	}
	wImplicit := openOutsideWindow(t, store, ctx, root, siblingWithSameName)
	fileImplicit := filepath.Join(siblingWithSameName, "implicit-denied.txt")
	testutil.FailErr(t, "write implicit", os.WriteFile(fileImplicit, []byte("implicit"), 0o600))
	closeAndSettle(t, ctx, wImplicit)
	if gotImp := walkEffectCounts(sessionWalk(t, store, ctx)); gotImp[outsideRel(t, fileImplicit)] != 0 {
		t.Fatalf("implicit data-subfolder spec unexpectedly recorded: %v", gotImp)
	}

	confine.SetProtectedObservationPathsSource(nil)
	w3 := openExplicitOutsideWindow(t, store, ctx, root, siblingWithSameName)
	fileBlocked := filepath.Join(siblingWithSameName, "missing-policy.txt")
	testutil.FailErr(t, "write blocked", os.WriteFile(fileBlocked, []byte("blocked"), 0o600))
	closeAndSettle(t, ctx, w3)
	if got3 := walkEffectCounts(sessionWalk(t, store, ctx)); got3[outsideRel(t, fileBlocked)] != 0 {
		t.Fatalf("command window did not fail closed without policy: %v", got3)
	}
}
