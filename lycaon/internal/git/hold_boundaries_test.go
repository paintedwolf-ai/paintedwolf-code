package git

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func seedMinimalGitDir(t *testing.T) (repoDir, gitDir string) {
	t.Helper()
	repoDir = t.TempDir()
	gitDir = filepath.Join(repoDir, ".git")
	for _, sub := range []string{"objects", "refs/heads", "refs/bisect"} {
		testutil.FailErr(t, "mkdir "+sub, os.MkdirAll(filepath.Join(gitDir, sub), 0o755))
	}
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	return repoDir, gitDir
}

func TestBisectReadAndClearBoundaries(t *testing.T) {
	ctx := context.Background()
	nonRepo := t.TempDir()

	if _, _, err := readBisectFile(ctx, nonRepo, "BISECT_START"); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("readBisectFile non-repo err = %v, want ErrNotRepository", err)
	}
	if err := StartBisect(ctx, nonRepo, nil, "", nil); err == nil {
		t.Fatal("StartBisect non-repo succeeded, want error")
	}

	repoDir, gitDir := seedMinimalGitDir(t)
	if val, ok, err := readBisectFile(ctx, repoDir, "BISECT_START"); err != nil || ok || val != "" {
		t.Fatalf("absent BISECT_START = (%q, %v, %v), want (\"\", false, nil)", val, ok, err)
	}
	testutil.FailErr(t, "write BISECT_START", os.WriteFile(filepath.Join(gitDir, "BISECT_START"), []byte("main\n"), 0o644))
	testutil.FailErr(t, "write custom keep", os.WriteFile(filepath.Join(gitDir, "CUSTOM_KEEP"), []byte("keep\n"), 0o644))

	val, ok, err := readBisectFile(ctx, repoDir, "BISECT_START")
	testutil.FailErr(t, "read BISECT_START", err)
	if !ok || strings.TrimSpace(val) != "main" {
		t.Fatalf("readBisectFile = (%q, %v), want (\"main\", true)", val, ok)
	}

	// Positive fast bisect refs parsing.
	badOID := strings.Repeat("a", 40)
	goodOID := strings.Repeat("b", 40)
	testutil.FailErr(t, "write bad ref", os.WriteFile(filepath.Join(gitDir, "refs/bisect/bad"), []byte(badOID+"\n"), 0o644))
	testutil.FailErr(t, "write good ref", os.WriteFile(filepath.Join(gitDir, "refs/bisect/good-"+goodOID), []byte(goodOID+"\n"), 0o644))
	state := BisectState{New: "bad", Old: "good"}
	if ok, err := readBisectRefsFast(repoDir, &state); err != nil || !ok {
		t.Fatalf("readBisectRefsFast returned (%v, %v) for valid refs", ok, err)
	}
	if state.Bad != badOID || len(state.Good) != 1 || state.Good[0] != goodOID {
		t.Fatalf("unexpected fast bisect state: %+v", state)
	}

	// Negative: invalid OID forces fallback.
	testutil.FailErr(t, "write invalid oid ref", os.WriteFile(filepath.Join(gitDir, "refs/bisect/bad"), []byte("not-a-sha\n"), 0o644))
	if ok, err := readBisectRefsFast(repoDir, &BisectState{New: "bad", Old: "good"}); err != nil || ok {
		t.Fatalf("readBisectRefsFast accepted invalid OID: (%v, %v)", ok, err)
	}
	testutil.FailErr(t, "restore valid bad ref", os.WriteFile(filepath.Join(gitDir, "refs/bisect/bad"), []byte(badOID+"\n"), 0o644))

	// Negative: packed-refs containing refs/bisect/ forces fallback.
	testutil.FailErr(t, "write packed-refs", os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(badOID+" refs/bisect/bad\n"), 0o644))
	if ok, err := readBisectRefsFast(repoDir, &BisectState{New: "bad", Old: "good"}); err != nil || ok {
		t.Fatalf("readBisectRefsFast did not bail out when packed-refs has refs/bisect/: (%v, %v)", ok, err)
	}
	testutil.FailErr(t, "remove packed-refs", os.Remove(filepath.Join(gitDir, "packed-refs")))

	// A new session removes only fixed bisectFiles and preserves non-bisect files.
	testutil.FailErr(t, "StartBisect", StartBisect(ctx, repoDir, nil, "", nil))
	if _, err := os.Stat(filepath.Join(gitDir, "BISECT_START")); !os.IsNotExist(err) {
		t.Fatalf("BISECT_START still exists after StartBisect: %v", err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "CUSTOM_KEEP")); err != nil {
		t.Fatalf("StartBisect removed unrelated file CUSTOM_KEEP: %v", err)
	}

	// BisectStart positive: reads branch name from HEAD fast path.
	gotStart, err := BisectStart(ctx, repoDir)
	testutil.FailErr(t, "BisectStart", err)
	if gotStart != "main" {
		t.Fatalf("BisectStart = %q, want %q", gotStart, "main")
	}
	// BisectStart positive detached commit: resolves loose commit object via readLooseGitObject.
	commitOID := writeTestLooseObject(t, gitDir, "commit", []byte("tree "+strings.Repeat("0", 40)+"\n\nmsg\n"))
	testutil.FailErr(t, "write detached commit HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(commitOID+"\n"), 0o644))
	gotDetached, err := BisectStart(ctx, repoDir)
	testutil.FailErr(t, "BisectStart detached commit", err)
	if gotDetached != commitOID {
		t.Fatalf("BisectStart detached = %q, want %q", gotDetached, commitOID)
	}
	// BisectStart negative: crafted symref outside refs/heads/ is not returned as a branch by fast path.
	testutil.FailErr(t, "write traversal HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: ../../../etc/passwd\n"), 0o644))
	if got, err := BisectStart(ctx, repoDir); err == nil {
		t.Fatalf("BisectStart accepted crafted traversal HEAD: %q", got)
	}
}

func writeTestLooseObject(t *testing.T, gitDir, kind string, body []byte) string {
	t.Helper()
	var raw bytes.Buffer
	_, _ = fmt.Fprintf(&raw, "%s %d\x00", kind, len(body))
	raw.Write(body)
	sum := sha1.Sum(raw.Bytes())
	oid := hex.EncodeToString(sum[:])

	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	_, err := zw.Write(raw.Bytes())
	testutil.FailErr(t, "zlib write loose object", err)
	testutil.FailErr(t, "zlib close loose object", zw.Close())

	objPath := filepath.Join(gitDir, "objects", oid[:2], oid[2:])
	testutil.FailErr(t, "mkdir loose shard", os.MkdirAll(filepath.Dir(objPath), 0o755))
	testutil.FailErr(t, "write loose object", os.WriteFile(objPath, compressed.Bytes(), 0o644))
	return oid
}

func TestFastRefBranchAndPerWorktreeBoundaries(t *testing.T) {
	for _, ref := range []string{"refs/bisect/bad", "refs/worktree/tmp", "refs/rewritten/1"} {
		if !isPerWorktreeRef(ref) {
			t.Fatalf("isPerWorktreeRef(%q) = false, want true", ref)
		}
	}
	for _, ref := range []string{"refs/heads/main", "refs/tags/v1", "../refs/bisect/bad", "refs/bisect"} {
		if isPerWorktreeRef(ref) {
			t.Fatalf("isPerWorktreeRef(%q) = true, want false", ref)
		}
	}

	repoDir, gitDir := seedMinimalGitDir(t)
	branch, err := ReadBranch(repoDir)
	testutil.FailErr(t, "ReadBranch main", err)
	if branch != "main" {
		t.Fatalf("ReadBranch = %q, want main", branch)
	}

	for _, rawHead := range []string{
		strings.Repeat("c", 40) + "\n",
		"ref: refs/tags/v1.0\n",
		"ref: ../../../etc/passwd\n",
	} {
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(rawHead), 0o644))
		got, err := ReadBranch(repoDir)
		testutil.FailErr(t, "ReadBranch non-branch", err)
		if got != "" {
			t.Fatalf("ReadBranch(%q) = %q, want empty", rawHead, got)
		}
	}
	if _, err := ReadBranch(t.TempDir()); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("ReadBranch non-repo err = %v, want ErrNotRepository", err)
	}
}

func buildTestV2Index(t *testing.T, relPath string, oidHex string, countOverride uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("DIRC")
	_ = binary.Write(&buf, binary.BigEndian, uint32(2))
	count := uint32(1)
	if countOverride > 0 {
		count = countOverride
	}
	_ = binary.Write(&buf, binary.BigEndian, count)

	var entry bytes.Buffer
	entry.Write(make([]byte, 24)) // ctime/mtime/dev/ino
	_ = binary.Write(&entry, binary.BigEndian, uint32(0o100644))
	entry.Write(make([]byte, 12)) // uid/gid/size
	oidBytes, err := hex.DecodeString(oidHex)
	testutil.FailErr(t, "decode oid", err)
	entry.Write(oidBytes)
	_ = binary.Write(&entry, binary.BigEndian, uint16(len(relPath)))
	entry.WriteString(relPath)
	entry.WriteByte(0)
	for entry.Len()%8 != 0 {
		entry.WriteByte(0)
	}
	buf.Write(entry.Bytes())
	sum := sha1.Sum(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes()
}

func seedLinkedWorktreeDir(t *testing.T) (wtDir, wtGitDir, commonDir string) {
	t.Helper()
	base := t.TempDir()
	commonDir = filepath.Join(base, "main", ".git")
	wtGitDir = filepath.Join(commonDir, "worktrees", "wt1")
	wtDir = filepath.Join(base, "wt1")
	for _, d := range []string{
		filepath.Join(commonDir, "objects"),
		filepath.Join(commonDir, "refs", "heads"),
		wtGitDir,
		wtDir,
	} {
		testutil.FailErr(t, "mkdir linked wt "+d, os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "write common HEAD", os.WriteFile(filepath.Join(commonDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write wt HEAD", os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write commondir", os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644))
	testutil.FailErr(t, "write gitdir back-pointer", os.WriteFile(filepath.Join(wtGitDir, "gitdir"), []byte(filepath.Join(wtDir, ".git")+"\n"), 0o644))
	testutil.FailErr(t, "write wt .git", os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644))
	return wtDir, wtGitDir, commonDir
}

func TestOperationIndexValidationBoundaries(t *testing.T) {
	ctx := context.Background()
	repoDir, gitDir := seedMinimalGitDir(t)
	oid := strings.Repeat("d", 40)

	// Positive: valid v2 DIRC index in normal repo.
	validIndex := buildTestV2Index(t, "dir/file.txt", oid, 0)
	testutil.FailErr(t, "write valid index", os.WriteFile(filepath.Join(gitDir, "index"), validIndex, 0o644))
	idx, ok, err := readOperationIndexFastWithLimit(repoDir, maxFastOperationIndexBytes)
	testutil.FailErr(t, "readOperationIndexFast valid", err)
	if !ok || len(idx) != 1 || idx[operationIndexKey{"dir/file.txt", 0}].oid != oid {
		t.Fatalf("readOperationIndexFast valid = (%+v, %v)", idx, ok)
	}

	// Positive: valid v2 DIRC index in linked worktree (repo.CommonDir != repo.GitDir).
	wtDir, wtGitDir, _ := seedLinkedWorktreeDir(t)
	testutil.FailErr(t, "write linked wt index", os.WriteFile(filepath.Join(wtGitDir, "index"), validIndex, 0o644))
	wtIdx, ok, err := readOperationIndexFastWithLimit(wtDir, maxFastOperationIndexBytes)
	testutil.FailErr(t, "readOperationIndexFast linked worktree", err)
	if !ok || len(wtIdx) != 1 || wtIdx[operationIndexKey{"dir/file.txt", 0}].oid != oid {
		t.Fatalf("readOperationIndexFast linked worktree = (%+v, %v)", wtIdx, ok)
	}

	// Ordinary fast-path misses: over-budget and nonpositive limits decline fast path without unbounded read.
	for _, limit := range []int64{16, 0, -1} {
		if _, ok, err := readOperationIndexFastWithLimit(repoDir, limit); err != nil || ok {
			t.Fatalf("limit=%d index = (ok=%v, err=%v), want (false, nil)", limit, ok, err)
		}
	}

	// Safety refusal: symlinked repo.GitDir/index escaping repo.GitDir returns ErrUnsafeGitStorage.
	outsideIndex := filepath.Join(t.TempDir(), "outside-index")
	testutil.FailErr(t, "write outside index", os.WriteFile(outsideIndex, validIndex, 0o600))
	testutil.FailErr(t, "remove index", os.Remove(filepath.Join(gitDir, "index")))
	testutil.FailErr(t, "symlink index outside", os.Symlink(outsideIndex, filepath.Join(gitDir, "index")))
	if _, ok, err := readOperationIndexFastWithLimit(repoDir, maxFastOperationIndexBytes); ok || !errors.Is(err, ErrUnsafeGitStorage) {
		t.Fatalf("symlinked index = (ok=%v, err=%v), want (false, ErrUnsafeGitStorage)", ok, err)
	}
	testutil.FailErr(t, "remove symlink index", os.Remove(filepath.Join(gitDir, "index")))

	// Ordinary fast-path misses: count > 100000, bad header, sharedindex.*, non-repo.
	testutil.FailErr(t, "write oversized count index", os.WriteFile(filepath.Join(gitDir, "index"), buildTestV2Index(t, "a.txt", oid, 100001), 0o644))
	if _, ok, err := readOperationIndexFastWithLimit(repoDir, maxFastOperationIndexBytes); err != nil || ok {
		t.Fatalf("count > 100000 = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	testutil.FailErr(t, "write corrupt index", os.WriteFile(filepath.Join(gitDir, "index"), []byte("NOT_DIRC_HEADER_DATA_PADDING_123456"), 0o644))
	if _, ok, err := readOperationIndexFastWithLimit(repoDir, maxFastOperationIndexBytes); err != nil || ok {
		t.Fatalf("non-DIRC header = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	testutil.FailErr(t, "write valid index again", os.WriteFile(filepath.Join(gitDir, "index"), validIndex, 0o644))
	testutil.FailErr(t, "write sharedindex", os.WriteFile(filepath.Join(gitDir, "sharedindex."+oid), []byte("DIRC"), 0o644))
	if _, ok, err := readOperationIndexFastWithLimit(repoDir, maxFastOperationIndexBytes); err != nil || ok {
		t.Fatalf("sharedindex.* = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, ok, err := readOperationIndexFastWithLimit(t.TempDir(), maxFastOperationIndexBytes); err != nil || ok {
		t.Fatalf("non-repo = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// Caller-level verification with bundled Git: ordinary fast-path miss falls back cleanly,
	// whereas symlinked index fails closed through both unfiltered and path-filtered callers.
	realRepo := t.TempDir()
	gittest.Init(t, realRepo)
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(realRepo, "a.txt"), []byte("hello\n"), 0o644))
	gittest.CommitAll(t, realRepo, "initial")

	fallbackEntries, err := readOperationIndexWithLimit(ctx, realRepo, hermeticOpts(0), 16, maxOperationIndexEntries)
	testutil.FailErr(t, "over-budget readOperationIndex fallback", err)
	wantOID := fallbackEntries[operationIndexKey{"a.txt", 0}].oid
	if !validObjectID(wantOID) {
		t.Fatalf("fallback readOperationIndex missing a.txt OID: %+v", fallbackEntries)
	}
	gotOID, err := (&Manager{}).IndexBlobOID(ctx, realRepo, "a.txt")
	testutil.FailErr(t, "IndexBlobOID positive", err)
	if gotOID != wantOID {
		t.Fatalf("IndexBlobOID = %q, want %q", gotOID, wantOID)
	}

	// Swap realRepo/.git/index with a symlink to a valid index outside the repo.
	realIndexPath := filepath.Join(realRepo, ".git", "index")
	rawRealIndex, err := os.ReadFile(realIndexPath)
	testutil.FailErr(t, "read real index", err)
	outsideRealIndex := filepath.Join(t.TempDir(), "escaped.index")
	testutil.FailErr(t, "write outside real index", os.WriteFile(outsideRealIndex, rawRealIndex, 0o600))
	testutil.FailErr(t, "remove real index", os.Remove(realIndexPath))
	testutil.FailErr(t, "symlink real index outside", os.Symlink(outsideRealIndex, realIndexPath))

	if _, err := readOperationIndex(ctx, realRepo, hermeticOpts(0)); !errors.Is(err, ErrUnsafeGitStorage) {
		t.Fatalf("unfiltered readOperationIndex on symlinked index err = %v, want ErrUnsafeGitStorage", err)
	}
	if _, err := (&Manager{}).IndexBlobOID(ctx, realRepo, "a.txt"); !errors.Is(err, ErrUnsafeGitStorage) {
		t.Fatalf("path-filtered IndexBlobOID on symlinked index err = %v, want ErrUnsafeGitStorage", err)
	}
}

func TestReadLooseGitObjectBoundaries(t *testing.T) {
	ctx := context.Background()
	repoDir, gitDir := seedMinimalGitDir(t)

	// Positive: reads valid loose blob confined under repo.CommonDir/objects.
	blobOID := writeTestLooseObject(t, gitDir, "blob", []byte("hello-loose-blob"))
	kind, body, ok, err := readLooseGitObject(repoDir, blobOID)
	testutil.FailErr(t, "readLooseGitObject valid", err)
	if !ok || kind != "blob" || string(body) != "hello-loose-blob" {
		t.Fatalf("readLooseGitObject(valid) = (%q, %q, %v)", kind, string(body), ok)
	}

	// Positive: linked worktree reads valid loose blob from repo.CommonDir/objects.
	wtDir, _, wtCommonDir := seedLinkedWorktreeDir(t)
	wtOID := writeTestLooseObject(t, wtCommonDir, "blob", []byte("linked-wt-blob"))
	kind, body, ok, err = readLooseGitObject(wtDir, wtOID)
	testutil.FailErr(t, "readLooseGitObject linked worktree", err)
	if !ok || kind != "blob" || string(body) != "linked-wt-blob" {
		t.Fatalf("readLooseGitObject(linked worktree) = (%q, %q, %v)", kind, string(body), ok)
	}

	// Safety refusal: symlinked objects/, objects/<aa>, and objects/<aa>/<rest> return ErrUnsafeGitStorage.
	outsideGit := t.TempDir()
	outsideOID := writeTestLooseObject(t, outsideGit, "blob", []byte("outside-secret-blob"))
	outsideObjRoot := filepath.Join(outsideGit, "objects")
	outsideShard := filepath.Join(outsideObjRoot, outsideOID[:2])
	outsideLeaf := filepath.Join(outsideShard, outsideOID[2:])

	t.Run("symlinked objects root refused", func(t *testing.T) {
		rDir, gDir := seedMinimalGitDir(t)
		testutil.FailErr(t, "remove objects", os.RemoveAll(filepath.Join(gDir, "objects")))
		testutil.FailErr(t, "symlink objects", os.Symlink(outsideObjRoot, filepath.Join(gDir, "objects")))
		if _, _, ok, err := readLooseGitObject(rDir, outsideOID); ok || !errors.Is(err, ErrUnsafeGitStorage) {
			t.Fatalf("symlinked objects root = (ok=%v, err=%v), want (false, ErrUnsafeGitStorage)", ok, err)
		}
		if _, err := readOperationBlob(ctx, rDir, operationIndexEntry{oid: outsideOID, mode: 0o644}); !errors.Is(err, ErrUnsafeGitStorage) {
			t.Fatalf("readOperationBlob on symlinked objects root err = %v, want ErrUnsafeGitStorage", err)
		}
		if _, err := ResolveOptionalObject(ctx, rDir, outsideOID); !errors.Is(err, ErrUnsafeGitStorage) {
			t.Fatalf("ResolveOptionalObject on symlinked objects root err = %v, want ErrUnsafeGitStorage", err)
		}
	})

	t.Run("symlinked fanout shard refused", func(t *testing.T) {
		rDir, gDir := seedMinimalGitDir(t)
		testutil.FailErr(t, "symlink shard", os.Symlink(outsideShard, filepath.Join(gDir, "objects", outsideOID[:2])))
		if _, _, ok, err := readLooseGitObject(rDir, outsideOID); ok || !errors.Is(err, ErrUnsafeGitStorage) {
			t.Fatalf("symlinked fanout shard = (ok=%v, err=%v), want (false, ErrUnsafeGitStorage)", ok, err)
		}
		if _, err := readOperationBlob(ctx, rDir, operationIndexEntry{oid: outsideOID, mode: 0o644}); !errors.Is(err, ErrUnsafeGitStorage) {
			t.Fatalf("readOperationBlob on symlinked shard err = %v, want ErrUnsafeGitStorage", err)
		}
	})

	t.Run("symlinked object leaf refused", func(t *testing.T) {
		rDir, gDir := seedMinimalGitDir(t)
		testutil.FailErr(t, "mkdir shard", os.MkdirAll(filepath.Join(gDir, "objects", outsideOID[:2]), 0o755))
		testutil.FailErr(t, "symlink leaf", os.Symlink(outsideLeaf, filepath.Join(gDir, "objects", outsideOID[:2], outsideOID[2:])))
		if _, _, ok, err := readLooseGitObject(rDir, outsideOID); ok || !errors.Is(err, ErrUnsafeGitStorage) {
			t.Fatalf("symlinked object leaf = (ok=%v, err=%v), want (false, ErrUnsafeGitStorage)", ok, err)
		}
		if _, err := readOperationBlob(ctx, rDir, operationIndexEntry{oid: outsideOID, mode: 0o644}); !errors.Is(err, ErrUnsafeGitStorage) {
			t.Fatalf("readOperationBlob on symlinked leaf err = %v, want ErrUnsafeGitStorage", err)
		}
	})

	// Ordinary misses: invalid OIDs, oversized loose object, non-repo directory.
	for _, badOID := range []string{
		"../../etc/passwd",
		"../" + strings.Repeat("a", 37),
		strings.Repeat("g", 40),
		"short",
		strings.Repeat("a", 20) + "\x00" + strings.Repeat("b", 19),
	} {
		if _, _, ok, err := readLooseGitObject(repoDir, badOID); err != nil || ok {
			t.Fatalf("invalid OID %q = (ok=%v, err=%v), want (false, nil)", badOID, ok, err)
		}
	}
	bigOID := writeTestLooseObject(t, gitDir, "blob", bytes.Repeat([]byte("z"), sourceblob.MaxRevisionContentBytes+1024))
	if _, _, ok, err := readLooseGitObject(repoDir, bigOID); err != nil || ok {
		t.Fatalf("oversized loose object = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, _, ok, err := readLooseGitObject(t.TempDir(), blobOID); err != nil || ok {
		t.Fatalf("non-repo = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// Caller-level ordinary miss with bundled Git: packed objects (absent as loose files)
	// fall back cleanly through readOperationBlob and ResolveOptionalObject.
	packedRepo := t.TempDir()
	gittest.Init(t, packedRepo)
	testutil.FailErr(t, "write packed.txt", os.WriteFile(filepath.Join(packedRepo, "packed.txt"), []byte("packed-body\n"), 0o644))
	gittest.CommitAll(t, packedRepo, "pack me")
	gittest.Run(t, packedRepo, "repack", "-a", "-d")

	packedBlobOID, err := (&Manager{}).IndexBlobOID(ctx, packedRepo, "packed.txt")
	testutil.FailErr(t, "IndexBlobOID packed.txt", err)
	if _, _, ok, err := readLooseGitObject(packedRepo, packedBlobOID); err != nil || ok {
		t.Fatalf("packed blob should be ordinary loose miss, got (ok=%v, err=%v)", ok, err)
	}
	gotBlob, err := readOperationBlob(ctx, packedRepo, operationIndexEntry{oid: packedBlobOID, mode: 0o644})
	testutil.FailErr(t, "readOperationBlob packed fallback", err)
	if string(gotBlob.Bytes) != "packed-body\n" {
		t.Fatalf("packed blob content = %q, want %q", string(gotBlob.Bytes), "packed-body\n")
	}
	headOID, err := ResolveOptionalObject(ctx, packedRepo, "HEAD")
	testutil.FailErr(t, "ResolveOptionalObject packed HEAD", err)
	if !validObjectID(headOID) {
		t.Fatalf("ResolveOptionalObject packed HEAD = %q, want valid OID", headOID)
	}
}

func TestSequenceStateAndConversionCacheKeyBoundaries(t *testing.T) {
	repoDir, gitDir := seedMinimalGitDir(t)
	repo := gitrepo.Repo{Root: repoDir, GitDir: gitDir, CommonDir: gitDir}

	// sequenceInProgress: negative when clean, positive when CHERRY_PICK_HEAD present.
	kind, err := sequenceInProgress(repo)
	testutil.FailErr(t, "sequenceInProgress clean", err)
	if kind != "" {
		t.Fatalf("clean sequenceInProgress = %q, want empty", kind)
	}
	testutil.FailErr(t, "write CHERRY_PICK_HEAD", os.WriteFile(filepath.Join(gitDir, "CHERRY_PICK_HEAD"), []byte(strings.Repeat("e", 40)+"\n"), 0o644))
	testutil.FailErr(t, "write unrelated secret", os.WriteFile(filepath.Join(gitDir, "UNRELATED_SECRET"), []byte("secret\n"), 0o600))
	kind, err = sequenceInProgress(repo)
	testutil.FailErr(t, "sequenceInProgress cherry-pick", err)
	if kind != "cherry-pick" {
		t.Fatalf("sequenceInProgress = %q, want cherry-pick", kind)
	}

	// copySequenceState copies fixed sequenceState entries and excludes unrelated files.
	scratch := t.TempDir()
	testutil.FailErr(t, "mkdir scratch .git", os.MkdirAll(filepath.Join(scratch, ".git"), 0o755))
	prep := &preparedOperation{scratch: scratch}
	testutil.FailErr(t, "copySequenceState", prep.copySequenceState(repo, scratch))
	if _, err := os.Stat(filepath.Join(scratch, ".git", "CHERRY_PICK_HEAD")); err != nil {
		t.Fatalf("expected CHERRY_PICK_HEAD in scratch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scratch, ".git", "UNRELATED_SECRET")); !os.IsNotExist(err) {
		t.Fatalf("copySequenceState leaked UNRELATED_SECRET: %v", err)
	}

	// repoConversionConfigCacheKey: positive without include, negative with include or empty layout.
	testutil.FailErr(t, "write safe config", os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n\tautocrlf = false\n"), 0o644))
	key := repoConversionConfigCacheKey(repo)
	if key == "" {
		t.Fatal("expected non-empty cache key for safe config")
	}
	testutil.FailErr(t, "write include config", os.WriteFile(filepath.Join(gitDir, "config"), []byte("[include]\n\tpath = /etc/gitconfig\n"), 0o644))
	if got := repoConversionConfigCacheKey(repo); got != "" {
		t.Fatalf("expected empty cache key when include present, got %q", got)
	}
	if got := repoConversionConfigCacheKey(gitrepo.Repo{}); got != "" {
		t.Fatalf("expected empty cache key for unresolved repo, got %q", got)
	}
}

func TestReadRestoreContentBoundaries(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte("top-secret-outside-bytes"), 0o600))

	// Absent path.
	absent, err := readRestoreContent(filepath.Join(dir, "missing"))
	testutil.FailErr(t, "read absent", err)
	if absent.Exists {
		t.Fatal("expected Exists=false for missing path")
	}

	// Positive regular file.
	regPath := filepath.Join(dir, "ok.txt")
	testutil.FailErr(t, "write ok", os.WriteFile(regPath, []byte("hello"), 0o644))
	reg, err := readRestoreContent(regPath)
	testutil.FailErr(t, "read regular", err)
	if !reg.Exists || string(reg.Bytes) != "hello" || reg.Size != 5 {
		t.Fatalf("unexpected regular content: %+v", reg)
	}

	// Negative: symlink records link target without following outside secret.
	linkPath := filepath.Join(dir, "sym")
	testutil.FailErr(t, "symlink", os.Symlink(outside, linkPath))
	sym, err := readRestoreContent(linkPath)
	testutil.FailErr(t, "read symlink", err)
	if !sym.Exists || string(sym.Bytes) != outside || strings.Contains(string(sym.Bytes), "top-secret") {
		t.Fatalf("symlink content followed target or wrong target: %q", string(sym.Bytes))
	}

	// Negative: oversized regular file does not buffer Bytes beyond MaxRevisionContentBytes.
	bigPath := filepath.Join(dir, "big.bin")
	big := bytes.Repeat([]byte("x"), sourceblob.MaxRevisionContentBytes+32)
	testutil.FailErr(t, "write big", os.WriteFile(bigPath, big, 0o644))
	bigRes, err := readRestoreContent(bigPath)
	testutil.FailErr(t, "read oversized", err)
	if bigRes.Bytes != nil || bigRes.Size != int64(len(big)) || bigRes.SHA256 == "" {
		t.Fatalf("oversized content not bounded: len(Bytes)=%d size=%d sha=%q", len(bigRes.Bytes), bigRes.Size, bigRes.SHA256)
	}

	// Negative: directory refused.
	if _, err := readRestoreContent(dir); err == nil {
		t.Fatal("readRestoreContent accepted directory")
	}
}

func TestAddWorktreeRefusesExistingPathAndInvalidRef(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := seedMinimalGitDir(t)
	existingDst := t.TempDir()

	mgr := &gitBranchManager{}
	if err := mgr.AddWorktree(ctx, repoDir, existingDst, "feature/test", "HEAD"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("AddWorktree existing dest err = %v, want already exists", err)
	}
	if err := mgr.AddWorktree(ctx, repoDir, filepath.Join(t.TempDir(), "new-wt"), "-bad-branch", "HEAD"); err == nil {
		t.Fatal("AddWorktree accepted leading-dash branch")
	}
	args, err := worktreeAddArgs(filepath.Join(t.TempDir(), "new-wt"), "feature/ok", "main")
	testutil.FailErr(t, "worktreeAddArgs valid", err)
	if len(args) < 3 {
		t.Fatalf("unexpected worktreeAddArgs: %v", args)
	}
}
