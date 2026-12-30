package layeredfs

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type logFixture struct {
	trunk, backing string
}

func newLogFixture(t *testing.T, seed map[string]string) logFixture {
	t.Helper()
	tmp := t.TempDir()
	f := logFixture{trunk: filepath.Join(tmp, "trunk"), backing: filepath.Join(tmp, "backing")}
	testutil.FailErr(t, "mkdir trunk", os.MkdirAll(f.trunk, 0o755))
	for rel, body := range seed {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(f.trunk, filepath.Dir(rel)), 0o755))
		testutil.FailErr(t, "seed "+rel, os.WriteFile(filepath.Join(f.trunk, rel), []byte(body), 0o644))
	}
	return f
}

func (f logFixture) config() Config {
	return Config{
		ViewID: "view-log", BackingDir: f.backing,
		Roots:        []RootSpec{{ID: "primary", Label: "primary", TrunkPath: f.trunk, IsPrimary: true}},
		FoldingProbe: func(string) NameFolding { return NameFolding{} },
	}
}

func (f logFixture) open(t *testing.T) *Core {
	t.Helper()
	c, err := New(f.config())
	testutil.FailErr(t, "New", err)
	return c
}

// exit drops a core the way an engine exit does: nothing is snapshotted or flushed.
func exit(c *Core) {
	c.wal.close()
	c.roots.close()
	c.backing.close()
}

func (f logFixture) resume(t *testing.T) (*Core, ResumeReport) {
	t.Helper()
	c, report, err := Resume(f.config())
	testutil.FailErr(t, "Resume", err)
	t.Cleanup(func() { _ = c.ReleaseView() })
	return c, report
}

// tree is everything a worker can observe under the root: each path's kind, mode, content or
// target, and attributes.
func tree(t *testing.T, c *Core) map[string]string {
	t.Helper()
	out := map[string]string{}
	var walk func(rel string)
	walk = func(rel string) {
		entries, err := c.ReadDir(primary(rel))
		testutil.FailErr(t, "ReadDir "+rel, err)
		for _, e := range entries {
			child := e.Name
			if rel != "." {
				child = rel + "/" + e.Name
			}
			attr, err := c.Lstat(primary(child))
			testutil.FailErr(t, "Lstat "+child, err)
			desc := fmt.Sprintf("%s %v %v", attr.Kind, attr.Mode, attr.Xattrs)
			switch attr.Kind {
			case EntryRegular:
				body, err := c.ReadFile(primary(child))
				testutil.FailErr(t, "ReadFile "+child, err)
				desc += " " + string(body)
			case EntrySymlink:
				desc += " -> " + attr.LinkTarget
			case EntryDirectory:
				walk(child)
			default:
			}
			out[child] = desc
		}
	}
	walk(".")
	return out
}

func changes(t *testing.T, c *Core) []string {
	t.Helper()
	entries, err := c.EnumerateChanges(true)
	testutil.FailErr(t, "EnumerateChanges", err)
	var out []string
	for _, e := range entries {
		out = append(out, fmt.Sprintf("%s %s deleted=%v content=%v", e.Path.Rel, e.Kind, e.Deleted, e.ContentChanged))
	}
	slices.Sort(out)
	return out
}

func requireSameView(t *testing.T, label string, want, got *Core) {
	t.Helper()
	if w, g := tree(t, want), tree(t, got); !maps(w, g) {
		t.Fatalf("%s: resumed tree\n%v\nwant\n%v", label, g, w)
	}
	if w, g := changes(t, want), changes(t, got); !slices.Equal(w, g) {
		t.Fatalf("%s: resumed changes\n%v\nwant\n%v", label, g, w)
	}
}

func maps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// workerSteps creates, renames, renames over, deletes and changes metadata, with no barrier.
func workerSteps(t *testing.T, c *Core) {
	t.Helper()
	must := func(label string, err error) { t.Helper(); testutil.FailErr(t, label, err) }
	_, err := c.WriteFile(primary("new.txt"), []byte("new\n"), 0o644)
	must("create", err)
	_, err = c.Mkdir(primary("dir"), 0o755)
	must("mkdir", err)
	_, err = c.WriteFile(primary("dir/inner.txt"), []byte("inner\n"), 0o644)
	must("create inner", err)
	must("rename file", c.Rename(primary("new.txt"), primary("dir/moved.txt")))
	must("rename over", c.Rename(primary("dir/inner.txt"), primary("keep.txt")))
	must("rename dir", c.Rename(primary("dir"), primary("renamed")))
	must("rename trunk dir", c.Rename(primary("src"), primary("lib")))
	must("delete trunk file", c.Unlink(primary("gone.txt"), false))
	_, err = c.Symlink("keep.txt", primary("link"))
	must("symlink", err)
	_, err = c.Link(primary("renamed/moved.txt"), primary("hard.txt"))
	must("hard link", err)
	_, err = c.SetAttr(primary("lib/a.go"), SetAttrRequest{Mode: new(fs.FileMode(0o600))})
	must("chmod", err)
	must("xattr", c.SetXattr(primary("keep.txt"), "user.note", []byte("x"), true))
	_, err = c.WriteFile(primary("lib/b.go"), []byte("package b // changed\n"), 0o644)
	must("rewrite", err)
}

var workerSeed = map[string]string{"keep.txt": "trunk keep\n", "gone.txt": "gone\n", "src/a.go": "package a\n", "src/b.go": "package b\n"}

// An engine that exits with no barrier leaves a namespace its next start restores exactly.
func TestResumeRestoresTheNamespaceAfterAnEngineExit(t *testing.T) {
	f := newLogFixture(t, workerSeed)
	c := f.open(t)
	workerSteps(t, c)
	if flushes := c.Stats().Flushes; flushes != 0 {
		t.Fatalf("the steps flushed %d times", flushes)
	}
	want := tree(t, c)
	wantChanges := changes(t, c)
	exit(c)

	resumed, report := f.resume(t)
	if report.TruncatedBytes != 0 || report.Records == 0 {
		t.Fatalf("report %+v", report)
	}
	if got := tree(t, resumed); !maps(got, want) {
		t.Fatalf("resumed tree\n%v\nwant\n%v", got, want)
	}
	if got := changes(t, resumed); !slices.Equal(got, wantChanges) {
		t.Fatalf("resumed changes\n%v\nwant\n%v", got, wantChanges)
	}

	// Replayed hard links must remain aliases through subsequent mutations.
	_, err := resumed.WriteFile(primary("hard.txt"), []byte("aliased-after-resume\n"), 0o644)
	testutil.FailErr(t, "write through replayed hard link", err)
	gotAlias, err := resumed.ReadFile(primary("renamed/moved.txt"))
	testutil.FailErr(t, "read hard link target after resume", err)
	if string(gotAlias) != "aliased-after-resume\n" {
		t.Fatalf("replayed hard link diverged: moved.txt = %q, want %q", string(gotAlias), "aliased-after-resume\n")
	}

	// The resumed view keeps recording, so a second exit loses nothing either.
	testutil.FailErr(t, "rename after resume", resumed.Rename(primary("keep.txt"), primary("kept.txt")))
	again, _, err := Resume(f.config())
	testutil.FailErr(t, "resume again", err)
	defer func() { _ = again.ReleaseView() }()
	requireSameView(t, "second resume", resumed, again)
	_, err = again.WriteFile(primary("renamed/moved.txt"), []byte("aliased-after-second-resume\n"), 0o644)
	testutil.FailErr(t, "write through second replayed hard link", err)
	gotAlias2, err := again.ReadFile(primary("hard.txt"))
	testutil.FailErr(t, "read hard link alias after second resume", err)
	if string(gotAlias2) != "aliased-after-second-resume\n" {
		t.Fatalf("second replayed hard link diverged: hard.txt = %q, want %q", string(gotAlias2), "aliased-after-second-resume\n")
	}
}

// Each mutation appends at most one record, and a record's size depends on what the mutation
// touched, not on the size of the tree beneath it.
func TestWorkingLogCostsOneRecordPerMutationAtAnyTreeSize(t *testing.T) {
	recordBytes := func(files int) int64 {
		seed := map[string]string{"target.txt": "t\n"}
		for i := range files {
			seed[fmt.Sprintf("bulk/f%04d.txt", i)] = "x\n"
		}
		f := newLogFixture(t, seed)
		c := f.open(t)
		defer func() { _ = c.ReleaseView() }()
		before := c.Stats().WorkingLogRecords
		testutil.FailErr(t, "rename", c.Rename(primary("target.txt"), primary("renamed.txt")))
		if got := c.Stats().WorkingLogRecords - before; got != 1 {
			t.Fatalf("a rename appended %d records", got)
		}
		info, err := os.Stat(filepath.Join(f.backing, "journal", workingLogName))
		testutil.FailErr(t, "stat log", err)
		return info.Size()
	}
	// The bound leaves room for the paths and timestamps one rename records, not for a listing.
	const recordBound = 4 << 10
	if small, large := recordBytes(10), recordBytes(1000); small > recordBound || large > recordBound {
		t.Fatalf("a rename logged %d bytes over 10 files and %d over 1000", small, large)
	}

	f := newLogFixture(t, nil)
	c := f.open(t)
	defer func() { _ = c.ReleaseView() }()
	h, _, err := c.Open(primary("data.bin"), OpenReadWrite|OpenCreate, 0o644)
	testutil.FailErr(t, "create", err)
	before := c.Stats().WorkingLogRecords
	for i := range 50 {
		_, err := c.WriteHandle(h, []byte("chunk"), int64(i*5))
		testutil.FailErr(t, "write", err)
	}
	if got := c.Stats().WorkingLogRecords - before; got != 0 {
		t.Fatalf("50 writes appended %d records", got)
	}
	testutil.FailErr(t, "close", c.CloseHandle(h))
}

// A torn final record is dropped, every record before it applies, and the loss is reported.
func TestResumeStopsBeforeATornRecordAndReportsIt(t *testing.T) {
	f := newLogFixture(t, workerSeed)
	c := f.open(t)
	_, err := c.WriteFile(primary("first.txt"), []byte("1\n"), 0o644)
	testutil.FailErr(t, "first", err)
	logPath := filepath.Join(f.backing, "journal", workingLogName)
	info, err := os.Stat(logPath)
	testutil.FailErr(t, "stat", err)
	complete := info.Size()
	testutil.FailErr(t, "second", c.Rename(primary("first.txt"), primary("second.txt")))
	exit(c)
	info, err = os.Stat(logPath)
	testutil.FailErr(t, "stat", err)
	testutil.FailErr(t, "tear", os.Truncate(logPath, complete+(info.Size()-complete)/2))

	resumed, report := f.resume(t)
	if report.TruncatedBytes != (info.Size()-complete)/2 {
		t.Fatalf("report %+v", report)
	}
	if _, err := resumed.Stat(primary("first.txt")); err != nil {
		t.Fatalf("the complete record was lost: %v", err)
	}
	if _, err := resumed.Stat(primary("second.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the torn rename applied: %v", err)
	}
	// Recording resumes after the last complete record.
	testutil.FailErr(t, "rename after resume", resumed.Rename(primary("first.txt"), primary("third.txt")))
	again, _, err := Resume(f.config())
	testutil.FailErr(t, "resume again", err)
	defer func() { _ = again.ReleaseView() }()
	requireSameView(t, "after torn tail", resumed, again)
}

// Compaction folds the log into a snapshot, and resuming applies the snapshot and the records after it.
func TestResumeAppliesTheSnapshotAndTheRecordsAfterIt(t *testing.T) {
	f := newLogFixture(t, workerSeed)
	c := f.open(t)
	workerSteps(t, c)
	c.wal.mu.Lock()
	c.mu.Lock()
	c.wal.seq++
	snap := c.state.snapshot(c.cfg.ViewID, c.wal.seq)
	c.mu.Unlock()
	testutil.FailErr(t, "snapshot", c.wal.writeSnapshot(snap))
	c.wal.mu.Unlock()
	testutil.FailErr(t, "rename after snapshot", c.Rename(primary("keep.txt"), primary("after.txt")))
	want, wantChanges := tree(t, c), changes(t, c)
	exit(c)

	resumed, report := f.resume(t)
	if !report.FromSnapshot || report.Records != 1 {
		t.Fatalf("report %+v", report)
	}
	if got := tree(t, resumed); !maps(got, want) {
		t.Fatalf("resumed tree\n%v\nwant\n%v", got, want)
	}
	if got := changes(t, resumed); !slices.Equal(got, wantChanges) {
		t.Fatalf("resumed changes\n%v\nwant\n%v", got, wantChanges)
	}
}

// Working storage with no log is not resumed as an empty view.
func TestResumeRefusesStorageWithoutALog(t *testing.T) {
	f := newLogFixture(t, workerSeed)
	c := f.open(t)
	_, err := c.WriteFile(primary("new.txt"), []byte("new\n"), 0o644)
	testutil.FailErr(t, "create", err)
	exit(c)
	testutil.FailErr(t, "remove log", os.Remove(filepath.Join(f.backing, "journal", workingLogName)))
	if _, _, err := Resume(f.config()); !errors.Is(err, ErrWorkingStateUnusable) {
		t.Fatalf("resume without a log: %v", err)
	}
}

func TestResumeRefusesUnknownFormatAndDamagedMiddleRecordWithoutDeletingWork(t *testing.T) {
	encodeFrame := func(t *testing.T, rec workingRecord) []byte {
		t.Helper()
		payload, err := json.Marshal(rec)
		testutil.FailErr(t, "marshal record", err)
		frame := make([]byte, workingRecordHeader+len(payload))
		binary.BigEndian.PutUint32(frame[0:4], uint32(len(payload)))
		binary.BigEndian.PutUint32(frame[4:8], crc32.Checksum(payload, workingLogCRC))
		copy(frame[workingRecordHeader:], payload)
		return frame
	}
	listWorkFiles := func(t *testing.T, workDir string) []string {
		t.Helper()
		entries, err := os.ReadDir(workDir)
		testutil.FailErr(t, "readdir work", err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		slices.Sort(names)
		return names
	}

	t.Run("unknown_record_format", func(t *testing.T) {
		f := newLogFixture(t, workerSeed)
		c := f.open(t)
		_, err := c.WriteFile(primary("a.txt"), []byte("alpha\n"), 0o644)
		testutil.FailErr(t, "write a.txt", err)
		_, err = c.WriteFile(primary("b.txt"), []byte("beta\n"), 0o644)
		testutil.FailErr(t, "write b.txt", err)
		exit(c)

		logPath := filepath.Join(f.backing, "journal", workingLogName)
		workDir := filepath.Join(f.backing, "work")
		workBefore := listWorkFiles(t, workDir)
		rawBefore, err := os.ReadFile(logPath)
		testutil.FailErr(t, "read log", err)

		futureFrame := encodeFrame(t, workingRecord{Format: workingStateFormat + 99, Seq: 99})
		combined := append(append([]byte(nil), rawBefore...), futureFrame...)
		testutil.FailErr(t, "write log with unknown format", os.WriteFile(logPath, combined, 0o600))

		if _, _, err := Resume(f.config()); !errors.Is(err, ErrWorkingStateUnusable) {
			t.Fatalf("Resume with unknown record format err = %v, want ErrWorkingStateUnusable", err)
		}
		rawAfter, err := os.ReadFile(logPath)
		testutil.FailErr(t, "read log after refusal", err)
		if !bytes.Equal(rawAfter, combined) {
			t.Fatalf("log was mutated/truncated on unknown record format: len=%d want=%d", len(rawAfter), len(combined))
		}
		if workAfter := listWorkFiles(t, workDir); !slices.Equal(workAfter, workBefore) {
			t.Fatalf("work files deleted on unknown record format: got %v, want %v", workAfter, workBefore)
		}
	})

	t.Run("damaged_middle_record_followed_by_valid_record", func(t *testing.T) {
		f := newLogFixture(t, workerSeed)
		c := f.open(t)
		_, err := c.WriteFile(primary("a.txt"), []byte("alpha\n"), 0o644)
		testutil.FailErr(t, "write a.txt", err)
		_, err = c.WriteFile(primary("b.txt"), []byte("beta\n"), 0o644)
		testutil.FailErr(t, "write b.txt", err)
		exit(c)

		logPath := filepath.Join(f.backing, "journal", workingLogName)
		workDir := filepath.Join(f.backing, "work")
		workBefore := listWorkFiles(t, workDir)
		raw, err := os.ReadFile(logPath)
		testutil.FailErr(t, "read log", err)
		if len(raw) <= workingRecordHeader {
			t.Fatalf("expected non-empty log, got %d bytes", len(raw))
		}
		// Flip one byte in the first record's payload while leaving the subsequent record intact.
		corrupted := append([]byte(nil), raw...)
		corrupted[workingRecordHeader] ^= 0xff
		testutil.FailErr(t, "write log with damaged middle record", os.WriteFile(logPath, corrupted, 0o600))

		if _, _, err := Resume(f.config()); !errors.Is(err, ErrWorkingStateUnusable) {
			t.Fatalf("Resume with damaged middle record err = %v, want ErrWorkingStateUnusable", err)
		}
		rawAfter, err := os.ReadFile(logPath)
		testutil.FailErr(t, "read log after refusal", err)
		if !bytes.Equal(rawAfter, corrupted) {
			t.Fatalf("log was mutated/truncated on damaged middle record: len=%d want=%d", len(rawAfter), len(corrupted))
		}
		if workAfter := listWorkFiles(t, workDir); !slices.Equal(workAfter, workBefore) {
			t.Fatalf("work files deleted on damaged middle record: got %v, want %v", workAfter, workBefore)
		}
	})
}

type staticGitInterceptor struct {
	gitDir string
}

func (g staticGitInterceptor) InterceptGitAccess(_ string, qpath QualifiedPath, _ bool) (GitInterceptOutcome, error) {
	if qpath.Rel == ".git" {
		return GitInterceptOutcome{Intercepted: true, RedirectRoot: g.gitDir}, nil
	}
	if sub, ok := filepath.Rel(".git", filepath.FromSlash(qpath.Rel)); ok == nil && sub != ".." && sub[0] != '.' {
		return GitInterceptOutcome{Intercepted: true, RedirectRoot: g.gitDir, RedirectRel: filepath.ToSlash(sub)}, nil
	}
	return GitInterceptOutcome{}, nil
}

func TestFailedRepositoryRenamePreservesBothNamesAndReplayableIdentities(t *testing.T) {
	f := newLogFixture(t, workerSeed)
	gitDir := filepath.Join(t.TempDir(), "private-git")
	testutil.FailErr(t, "mkdir refs/heads", os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755))

	cfg := f.config()
	cfg.GitInterceptor = staticGitInterceptor{gitDir: gitDir}
	c, err := New(cfg)
	testutil.FailErr(t, "New core with git interceptor", err)

	qpA := primary(".git/refs/heads/a")
	qpB := primary(".git/refs/heads/b")
	_, err = c.WriteFile(qpA, []byte("oid-a\n"), 0o644)
	testutil.FailErr(t, "write ref a", err)
	_, err = c.WriteFile(qpB, []byte("oid-b\n"), 0o644)
	testutil.FailErr(t, "write ref b", err)

	attrABefore, err := c.Lstat(qpA)
	testutil.FailErr(t, "Lstat a before", err)
	attrBBefore, err := c.Lstat(qpB)
	testutil.FailErr(t, "Lstat b before", err)

	// Replace host destination b with a non-empty directory so os.Rename(srcHost, dstHost) fails
	// deterministically (even when running as root).
	dstHost := filepath.Join(gitDir, "refs", "heads", "b")
	testutil.FailErr(t, "remove host b file", os.Remove(dstHost))
	testutil.FailErr(t, "mkdir host b dir", os.MkdirAll(filepath.Join(dstHost, "blocker"), 0o755))

	if err := c.Rename(qpA, qpB); err == nil {
		t.Fatal("expected repository Rename to fail when host rename fails")
	}

	// Restore host b file so both names remain readable and verifiable across live Core and Resume.
	testutil.FailErr(t, "remove blocker dir", os.RemoveAll(dstHost))
	testutil.FailErr(t, "restore host b file", os.WriteFile(dstHost, []byte("oid-b\n"), 0o644))

	attrAAfter, err := c.Lstat(qpA)
	testutil.FailErr(t, "Lstat a after failed rename", err)
	attrBAfter, err := c.Lstat(qpB)
	testutil.FailErr(t, "Lstat b after failed rename", err)
	if attrAAfter.NodeID != attrABefore.NodeID || attrBAfter.NodeID != attrBBefore.NodeID {
		t.Fatalf("node identities mutated on failed rename: a=%d->%d b=%d->%d",
			attrABefore.NodeID, attrAAfter.NodeID, attrBBefore.NodeID, attrBAfter.NodeID)
	}
	gotA, err := c.ReadFile(qpA)
	testutil.FailErr(t, "ReadFile a after failed rename", err)
	gotB, err := c.ReadFile(qpB)
	testutil.FailErr(t, "ReadFile b after failed rename", err)
	if string(gotA) != "oid-a\n" || string(gotB) != "oid-b\n" {
		t.Fatalf("contents after failed rename: a=%q b=%q", string(gotA), string(gotB))
	}

	exit(c)
	resumed, _, err := Resume(cfg)
	testutil.FailErr(t, "Resume after failed repository rename", err)
	defer func() { _ = resumed.ReleaseView() }()

	resA, err := resumed.Lstat(qpA)
	testutil.FailErr(t, "resumed Lstat a", err)
	resB, err := resumed.Lstat(qpB)
	testutil.FailErr(t, "resumed Lstat b", err)
	if resA.NodeID != attrABefore.NodeID || resB.NodeID != attrBBefore.NodeID {
		t.Fatalf("resumed node identities mismatch: a=%d want=%d, b=%d want=%d",
			resA.NodeID, attrABefore.NodeID, resB.NodeID, attrBBefore.NodeID)
	}
}
