package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	resourceguard.VerifyNoLeaks(m, nil)
}

func runGitTestCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, code, err := gitexec.Run(t.Context(), dir, args, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		ExtraConfig: []string{
			"user.name=Test",
			"user.email=test@example.com",
		},
	})
	if err != nil || code != 0 {
		t.Fatalf("git %v in %s failed (exit %d): %v\n%s", args, dir, code, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestCheckpointGitImportPackedRepositoryAndSubmoduleGitlink(t *testing.T) {
	t.Parallel()
	srcRepo := t.TempDir()
	runGitTestCmd(t, srcRepo, "init", "-q")
	testutil.FailErr(t, "write file.txt", os.WriteFile(filepath.Join(srcRepo, "file.txt"), []byte("packed-content\n"), 0o644))
	runGitTestCmd(t, srcRepo, "add", "file.txt")

	// Register a 160000 submodule gitlink pointing to an external submodule commit OID not in srcRepo.
	submodOID := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	runGitTestCmd(t, srcRepo, "update-index", "--add", "--cacheinfo", "160000,"+submodOID+",submod")
	treeOID := runGitTestCmd(t, srcRepo, "write-tree")
	commitOID := runGitTestCmd(t, srcRepo, "commit-tree", treeOID, "-m", "commit with submodule")
	runGitTestCmd(t, srcRepo, "update-ref", "refs/heads/feat", commitOID)
	runGitTestCmd(t, srcRepo, "tag", "-a", "-m", "annotated release", "v1.0", commitOID)
	tagOID := runGitTestCmd(t, srcRepo, "rev-parse", "refs/tags/v1.0")

	// Pack all objects and prune loose objects so reachable validation must read from packfiles.
	runGitTestCmd(t, srcRepo, "repack", "-a", "-d", "-q")
	runGitTestCmd(t, srcRepo, "prune-packed", "-q")

	storeDir := t.TempDir()
	store, err := NewStore(storeDir)
	testutil.FailErr(t, "NewStore", err)

	cpPackDir := filepath.Join(store.RootDir(), "checkpoints", "chk-pack-1", "git-objects", "pack")
	testutil.FailErr(t, "mkdir cpPackDir", os.MkdirAll(cpPackDir, 0o755))
	packEntries, err := os.ReadDir(filepath.Join(srcRepo, ".git", "objects", "pack"))
	testutil.FailErr(t, "ReadDir pack", err)
	for _, pe := range packEntries {
		if !pe.IsDir() {
			srcP := filepath.Join(srcRepo, ".git", "objects", "pack", pe.Name())
			testutil.FailErr(t, "copy pack asset", copyTestFile(srcP, filepath.Join(cpPackDir, pe.Name())))
		}
	}

	dstRepo := t.TempDir()
	runGitTestCmd(t, dstRepo, "init", "-q")

	imported, err := ImportAndValidateCheckpointGitRefs(
		t.Context(),
		GitObjectSources{StoreDir: store.RootDir()},
		"chk-pack-1",
		"w-pack",
		PrivateGitSnapshot{Refs: map[string]string{
			"refs/heads/feat": commitOID,
			"refs/tags/v1.0":  tagOID,
		}},
		map[string]string{"primary": dstRepo},
		"primary",
	)
	testutil.FailErr(t, "ImportAndValidateCheckpointGitRefs packed+submodule", err)

	if imported["refs/lycaon/workers/w-pack/heads/feat"] != commitOID || imported["refs/lycaon/checkpoints/chk-pack-1/tags/v1.0"] != tagOID {
		t.Fatalf("unexpected imported refs: %v", imported)
	}
	gotRef := runGitTestCmd(t, dstRepo, "rev-parse", "refs/lycaon/workers/w-pack/heads/feat")
	if gotRef != commitOID {
		t.Fatalf("rev-parse feat = %s, want %s", gotRef, commitOID)
	}
}

func TestCheckpointGitImportRefusesMalformedObjectsAndInvalidRefNames(t *testing.T) {
	t.Parallel()
	dstRepo := t.TempDir()
	runGitTestCmd(t, dstRepo, "init", "-q")
	storeDir := t.TempDir()

	// Validly hashed objects whose targets are malformed never reach the destination or its refs.
	for id, object := range map[string]struct{ kind, body string }{
		"chk-bad-1": {"commit", "tree x\nauthor A <a@b.c> 1 +0000\ncommitter A <a@b.c> 1 +0000\n\nmsg\n"},
		"chk-bad-2": {"tag", "object y\ntype commit\ntag v1\ntagger A <a@b.c> 1 +0000\n\nmsg\n"},
	} {
		oid, err := gittest.WriteLooseObject(CheckpointGitObjectsDir(storeDir, id, ""), object.kind, []byte(object.body))
		testutil.FailErr(t, "write "+object.kind, err)
		_, err = ImportAndValidateCheckpointGitRefs(
			t.Context(), GitObjectSources{StoreDir: storeDir}, id, "w-bad",
			PrivateGitSnapshot{Refs: map[string]string{"refs/heads/bad": oid}},
			map[string]string{"primary": dstRepo},
			"primary",
		)
		if !errors.Is(err, ErrCheckpointGitBoundary) {
			t.Fatalf("malformed %s: %v", object.kind, err)
		}
	}
	if refs := runGitTestCmd(t, dstRepo, "for-each-ref"); refs != "" {
		t.Fatalf("a refused import moved refs: %s", refs)
	}

	for _, badRef := range []string{"refs/heads/a..b", "refs/heads/a@{0}", "refs/heads/a.lock", "refs/heads/.hidden", "refs/heads/a~1"} {
		if _, vErr := ValidateGitRefName(badRef); vErr == nil {
			t.Fatalf("expected ValidateGitRefName(%q) to fail", badRef)
		}
	}
}

func TestCheckpointGitImportPackedRefsConcurrentCASAndAuthorizedGitDirs(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	commonGit := filepath.Join(baseDir, "common-git")
	worktreeGit := filepath.Join(baseDir, "worktree-git")
	primary := filepath.Join(baseDir, "worktree")
	for _, d := range []string{filepath.Join(commonGit, "objects"), worktreeGit, primary} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "write .git", os.WriteFile(filepath.Join(primary, ".git"), []byte("gitdir: ../worktree-git\n"), 0o644))
	testutil.FailErr(t, "write commondir", os.WriteFile(filepath.Join(worktreeGit, "commondir"), []byte("../common-git\n"), 0o644))

	storeParent := filepath.Join(baseDir, "store-parent")
	storeDir := filepath.Join(storeParent, "store")
	_, err := NewStore(storeDir)
	testutil.FailErr(t, "NewStore", err)

	var oidA, oidB string
	for _, id := range []string{"chk-auth", "chk-packed-conflict", "chk-crash"} {
		oidA, err = gittest.WriteLooseObject(CheckpointGitObjectsDir(storeDir, id, ""), "blob", []byte("blob-A\n"))
		testutil.FailErr(t, "write oidA", err)
	}
	oidB, err = gittest.WriteLooseObject(CheckpointGitObjectsDir(storeDir, "chk-seed-b", ""), "blob", []byte("blob-B\n"))
	testutil.FailErr(t, "write oidB", err)

	// 1. Unauthorized external gitdir/commondir must fail with ErrUnauthorizedGitDir.
	if _, err := ImportAndValidateCheckpointGitRefs(
		t.Context(), GitObjectSources{StoreDir: storeDir}, "chk-auth", "w-1",
		PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feat": oidA}},
		map[string]string{"primary": primary},
		"primary",
	); !errors.Is(err, ErrUnauthorizedGitDir) {
		t.Fatalf("expected ErrUnauthorizedGitDir without authorized dirs, got %v", err)
	}

	// 2. Objects outside the checkpoint's own are never a source.
	siblingObjs := filepath.Join(storeParent, ".git", "objects")
	siblingOID, err := gittest.WriteLooseObject(siblingObjs, "blob", []byte("sibling-only\n"))
	testutil.FailErr(t, "write sibling blob", err)
	if _, err := ImportAndValidateCheckpointGitRefs(
		t.Context(), GitObjectSources{StoreDir: storeDir}, "chk-sib", "w-1",
		PrivateGitSnapshot{Refs: map[string]string{"refs/heads/sib": siblingOID}},
		map[string]string{"primary": primary},
		"primary",
		worktreeGit, commonGit,
	); !errors.Is(err, ErrCheckpointGitBoundary) {
		t.Fatalf("an object outside the checkpoint was published: %v", err)
	}

	// 3. Conflicting ref in packed-refs (with no loose ref) must be rejected with ErrCheckpointRefConflict.
	packedRefsContent := fmt.Sprintf("# pack-refs with: peeled fully-peeled sorted\n%s refs/lycaon/workers/w-1/heads/packed\n", oidB)
	testutil.FailErr(t, "write packed-refs", os.WriteFile(filepath.Join(commonGit, "packed-refs"), []byte(packedRefsContent), 0o644))
	if _, err := ImportAndValidateCheckpointGitRefs(
		t.Context(), GitObjectSources{StoreDir: storeDir}, "chk-packed-conflict", "w-1",
		PrivateGitSnapshot{Refs: map[string]string{"refs/heads/packed": oidA}},
		map[string]string{"primary": primary},
		"primary",
		worktreeGit, commonGit,
	); !errors.Is(err, ErrCheckpointRefConflict) {
		t.Fatalf("expected ErrCheckpointRefConflict against packed-refs, got %v", err)
	}

	// 4. Crash/retry recovery: pre-seed incomplete GitRefImportRecord and one ref already applied, then retry.
	workerRefPath := filepath.Join(commonGit, "refs", "lycaon", "workers", "w-1", "heads", "ok")
	testutil.FailErr(t, "mkdir worker ref dir", os.MkdirAll(filepath.Dir(workerRefPath), 0o755))
	testutil.FailErr(t, "pre-apply worker ref", os.WriteFile(workerRefPath, []byte(oidA+"\n"), 0o644))
	intentPath := filepath.Join(storeDir, "promotions", "git-import-w-1--chk-crash.json")
	intentRec := GitRefImportRecord{
		CheckpointID: "chk-crash", WorkerID: "w-1",
		PlannedRefs: map[string]string{
			"refs/lycaon/workers/w-1/heads/ok":           oidA,
			"refs/lycaon/checkpoints/chk-crash/heads/ok": oidA,
		},
	}
	rawIntent, _ := json.Marshal(intentRec)
	testutil.FailErr(t, "write intent", os.WriteFile(intentPath, rawIntent, 0o600))
	if _, err := ImportAndValidateCheckpointGitRefs(
		t.Context(), GitObjectSources{StoreDir: storeDir}, "chk-crash", "w-1",
		PrivateGitSnapshot{Refs: map[string]string{"refs/heads/ok": oidA}},
		map[string]string{"primary": primary},
		"primary",
		worktreeGit, commonGit,
	); err != nil {
		t.Fatalf("crash recovery retry failed: %v", err)
	}
	for _, refName := range []string{
		"refs/lycaon/workers/w-1/heads/ok",
		"refs/lycaon/checkpoints/chk-crash/heads/ok",
	} {
		rawRef, err := os.ReadFile(filepath.Join(commonGit, filepath.FromSlash(refName)))
		testutil.FailErr(t, "read recovered ref "+refName, err)
		if got := strings.TrimSpace(string(rawRef)); got != oidA {
			t.Fatalf("recovered ref %s = %q, want %q", refName, got, oidA)
		}
	}
	// The intent stays as the record of the finished import.
	rawDone, err := os.ReadFile(intentPath)
	testutil.FailErr(t, "read import record", err)
	var done GitRefImportRecord
	testutil.FailErr(t, "decode import record", json.Unmarshal(rawDone, &done))
	if !done.Completed || !maps.Equal(done.PlannedRefs, intentRec.PlannedRefs) {
		t.Fatalf("import record after recovery = %+v, want completed", done)
	}

	// 5. Concurrent conflicting imports racing on the same destination ref.
	_, err = ImportAndValidateCheckpointGitRefs(
		t.Context(), GitObjectSources{StoreDir: storeDir}, "chk-seed-b", "w-seed",
		PrivateGitSnapshot{Refs: map[string]string{"refs/heads/seed": oidB}},
		map[string]string{"primary": primary},
		"primary",
		worktreeGit, commonGit,
	)
	testutil.FailErr(t, "seed oidB", err)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	oids := []string{oidA, oidB}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = ImportAndValidateCheckpointGitRefs(
				context.Background(), GitObjectSources{StoreDir: ""}, "", "w-race",
				PrivateGitSnapshot{Refs: map[string]string{"refs/heads/race": oids[idx]}},
				map[string]string{"primary": primary},
				"primary",
				worktreeGit, commonGit,
			)
		}(i)
	}
	wg.Wait()
	if (errs[0] == nil && errs[1] == nil) || (errs[0] != nil && errs[1] != nil) {
		t.Fatalf("expected exactly one concurrent winner and one conflict, got err0=%v err1=%v", errs[0], errs[1])
	}
	loserErr := errs[0]
	if loserErr == nil {
		loserErr = errs[1]
	}
	if !errors.Is(loserErr, ErrCheckpointRefConflict) {
		t.Fatalf("expected loser error to wrap ErrCheckpointRefConflict, got %v", loserErr)
	}
}

func copyTestFile(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, raw, 0o444)
}

func TestLinkedMetadataNamesSurviveResolution(t *testing.T) {
	base := t.TempDir()
	root, admin, common := filepath.Join(base, "worktree"), filepath.Join(base, "admin "), filepath.Join(base, "shared ")
	for _, dir := range []string{root, admin, common, filepath.Join(base, "admin"), filepath.Join(base, "shared")} {
		testutil.FailErr(t, "make folder", os.Mkdir(dir, 0o755))
	}
	testutil.FailErr(t, "link worktree", os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: ../admin \r\n"), 0o644))
	testutil.FailErr(t, "link shared folder", os.WriteFile(filepath.Join(admin, "commondir"), []byte("../shared \n"), 0o644))
	gotAdmin, gotCommon, err := ResolveGitDirs(root, admin, common)
	testutil.FailErr(t, "resolve linked metadata", err)
	if gotAdmin != admin || gotCommon != common {
		t.Fatalf("resolved (%q, %q), want (%q, %q)", gotAdmin, gotCommon, admin, common)
	}
	if _, _, err := ResolveGitDirs(root, filepath.Join(base, "admin"), filepath.Join(base, "shared")); !errors.Is(err, ErrUnauthorizedGitDir) {
		t.Fatalf("approval for different directories admitted the worktree: %v", err)
	}
}
