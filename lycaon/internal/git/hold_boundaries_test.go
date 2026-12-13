package git

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // Git index trailer is SHA-1
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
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
	if err := ClearBisect(ctx, nonRepo); err == nil {
		t.Fatal("ClearBisect non-repo succeeded, want error")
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
	if !readBisectRefsFast(repoDir, &state) {
		t.Fatal("readBisectRefsFast returned false for valid refs")
	}
	if state.Bad != badOID || len(state.Good) != 1 || state.Good[0] != goodOID {
		t.Fatalf("unexpected fast bisect state: %+v", state)
	}

	// Negative: invalid OID forces fallback.
	testutil.FailErr(t, "write invalid oid ref", os.WriteFile(filepath.Join(gitDir, "refs/bisect/bad"), []byte("not-a-sha\n"), 0o644))
	if readBisectRefsFast(repoDir, &BisectState{New: "bad", Old: "good"}) {
		t.Fatal("readBisectRefsFast accepted invalid OID")
	}
	testutil.FailErr(t, "restore valid bad ref", os.WriteFile(filepath.Join(gitDir, "refs/bisect/bad"), []byte(badOID+"\n"), 0o644))

	// Negative: packed-refs containing refs/bisect/ forces fallback.
	testutil.FailErr(t, "write packed-refs", os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(badOID+" refs/bisect/bad\n"), 0o644))
	if readBisectRefsFast(repoDir, &BisectState{New: "bad", Old: "good"}) {
		t.Fatal("readBisectRefsFast did not bail out when packed-refs has refs/bisect/")
	}
	testutil.FailErr(t, "remove packed-refs", os.Remove(filepath.Join(gitDir, "packed-refs")))

	// ClearBisect removes only fixed bisectFiles and preserves non-bisect files.
	testutil.FailErr(t, "ClearBisect", ClearBisect(ctx, repoDir))
	if _, err := os.Stat(filepath.Join(gitDir, "BISECT_START")); !os.IsNotExist(err) {
		t.Fatalf("BISECT_START still exists after ClearBisect: %v", err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "CUSTOM_KEEP")); err != nil {
		t.Fatalf("ClearBisect removed unrelated file CUSTOM_KEEP: %v", err)
	}

	// BisectStart positive: reads branch name from HEAD fast path.
	gotStart, err := BisectStart(ctx, repoDir)
	testutil.FailErr(t, "BisectStart", err)
	if gotStart != "main" {
		t.Fatalf("BisectStart = %q, want %q", gotStart, "main")
	}
	// BisectStart negative: cancelled context with non-refs/heads HEAD refuses fast path.
	testutil.FailErr(t, "write non-branch HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/tags/v1\n"), 0o644))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := BisectStart(cancelled, repoDir); err == nil {
		t.Fatal("BisectStart succeeded with cancelled context and non-branch HEAD")
	}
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
	sum := sha1.Sum(buf.Bytes()) //nolint:gosec // Git index trailer is SHA-1
	buf.Write(sum[:])
	return buf.Bytes()
}

func TestOperationIndexValidationBoundaries(t *testing.T) {
	repoDir, gitDir := seedMinimalGitDir(t)
	oid := strings.Repeat("d", 40)

	// Positive: valid v2 DIRC index.
	testutil.FailErr(t, "write valid index", os.WriteFile(filepath.Join(gitDir, "index"), buildTestV2Index(t, "dir/file.txt", oid, 0), 0o644))
	idx, ok := readOperationIndexFast(repoDir)
	if !ok || len(idx) != 1 || idx[operationIndexKey{"dir/file.txt", 0}].oid != oid {
		t.Fatalf("readOperationIndexFast valid = (%+v, %v)", idx, ok)
	}

	// Negative: traversal path in index rejected.
	testutil.FailErr(t, "write traversal index", os.WriteFile(filepath.Join(gitDir, "index"), buildTestV2Index(t, "../escape.txt", oid, 0), 0o644))
	if _, ok := readOperationIndexFast(repoDir); ok {
		t.Fatal("readOperationIndexFast accepted ../escape.txt")
	}

	// Negative: entry count above 100000 rejected.
	testutil.FailErr(t, "write oversized count index", os.WriteFile(filepath.Join(gitDir, "index"), buildTestV2Index(t, "a.txt", oid, 100001), 0o644))
	if _, ok := readOperationIndexFast(repoDir); ok {
		t.Fatal("readOperationIndexFast accepted count > 100000")
	}

	// Negative: bad header rejected.
	testutil.FailErr(t, "write corrupt index", os.WriteFile(filepath.Join(gitDir, "index"), []byte("NOT_DIRC_HEADER_DATA_PADDING_123456"), 0o644))
	if _, ok := readOperationIndexFast(repoDir); ok {
		t.Fatal("readOperationIndexFast accepted non-DIRC header")
	}

	// Negative: parseRepoPath and readOperationIndex reject traversal / cancelled context.
	if _, err := parseRepoPath([]byte("../escape")); err == nil {
		t.Fatal("parseRepoPath accepted ../escape")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readOperationIndex(cancelled, repoDir, hermeticOpts(0), "a.txt"); err == nil {
		t.Fatal("readOperationIndex succeeded with cancelled context")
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
