package gitcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/native/patchapply"
)

type pinLog struct {
	mu   sync.Mutex
	pins []toolcontract.ExecutionRevision
}

func (l *pinLog) AppendRevisionPin(_ context.Context, _ string, pin toolcontract.ExecutionRevision) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pins = append(l.pins, pin)
	return pin.Validate()
}

// newApplyHarness is the Git harness with the program's staged publication.
// Its tree: a.txt "one\nTWO\nthree\n" against HEAD's "one\ntwo\nthree\n",
// staged.txt staged, new.txt untracked.
func newApplyHarness(t *testing.T) *harness {
	h := newHarness(t)
	b := h.owners.Boundary
	owners, err := mutation.NewOwners(native.ExecutionRevisions{Boundary: b}, &pinLog{}, mutation.Operations{Write: &native.WriteTool{Boundary: b}, Delete: &native.DeleteTool{Boundary: b},
		Move: &native.MoveTool{Boundary: b}, Copy: &native.CopyTool{Boundary: b}, Mkdir: &native.MkdirTool{Boundary: b}, Chmod: &native.ChmodTool{Boundary: b},
		Chown: &native.ChownTool{Boundary: b}, Times: &native.TimesTool{Boundary: b}, Extract: &native.ExtractArchiveTool{Boundary: b}})
	testutil.FailErr(t, "mutation owners", err)
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	owners.Revisions.Memory, err = toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	h.filesystem = owners
	return h
}

func (h *harness) read(name string) string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.root, name))
	testutil.FailErr(h.t, "read "+name, err)
	return string(data)
}

func (h *harness) absent(name string) bool {
	_, err := os.Lstat(filepath.Join(h.root, name))
	return os.IsNotExist(err)
}

func (h *harness) apply(stdin string, words ...string) run {
	h.t.Helper()
	h.stdin = stdin
	defer func() { h.stdin = "" }()
	return h.exec(append([]string{"git", "apply"}, words...)...)
}

// sample modifies a.txt, creates c.txt, and deletes sub/b.txt against HEAD.
const sample = `diff --git a/a.txt b/a.txt
index 4cb29ea..e1c6e7d 100644
--- a/a.txt
+++ b/a.txt
@@ -1,3 +1,4 @@
 one
 two
 three
+four
diff --git a/c.txt b/c.txt
new file mode 100644
index 0000000..f2ad6c7
--- /dev/null
+++ b/c.txt
@@ -0,0 +1 @@
+c
diff --git a/sub/b.txt b/sub/b.txt
deleted file mode 100644
index 9f5d2bc..0000000
--- a/sub/b.txt
+++ /dev/null
@@ -1 +0,0 @@
-bee
`

func (h *harness) clean() {
	h.t.Helper()
	h.git("reset", "-q", "--hard")
	h.git("clean", "-q", "-fd")
}

func TestApplyReportsMatchBundledGit(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.write("rename-src/long/path/name.txt", strings.Repeat("line\n", 40))
	h.write("tool.sh", "#!/bin/sh\n")
	h.git("add", ".")
	h.git("commit", "-q", "-m", "fixtures")
	h.git("mv", "rename-src/long/path/name.txt", "rename-src/long/path/moved.txt")
	h.write("rename-src/long/path/moved.txt", strings.Repeat("line\n", 39)+"changed\n")
	testutil.FailErr(t, "chmod", os.Chmod(filepath.Join(h.root, "tool.sh"), 0o755))
	h.write("img.bin", "\x00\x01\x02\x03")
	h.write("a.txt", strings.Repeat("x\n", 90))
	h.git("add", "-A")
	diff := h.git("diff", "--cached", "--binary", "-M")
	h.write("change.diff", diff)
	h.git("reset", "-q", "--hard")
	for _, words := range [][]string{{"--stat"}, {"--numstat"}, {"--summary"}, {"--stat", "--summary"}, {"--numstat", "-R"}, {"--stat", "-p1"}, {"--numstat", "--directory=deep/root"}} {
		args := append(append([]string{}, words...), "change.diff")
		want, wantErr, wantStatus := h.direct(h.root, append([]string{"apply"}, args...)...)
		r := h.apply("", args...)
		if r.err != nil || r.result.Status != wantStatus || r.stdout != want || r.stderr != wantErr || r.result.EffectCertainty != toolcontract.EffectNone {
			t.Fatalf("git apply %v:\ngot  %d %q %q %v\nwant %d %q %q", words, r.result.Status, r.stdout, r.stderr, r.err, wantStatus, want, wantErr)
		}
	}
}

func TestApplyWritesTheWorkTreeOnlyWhenEverySectionApplies(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.clean()
	r := h.apply(sample)
	if r.err != nil || r.result.Status != 0 || r.result.EffectCertainty != toolcontract.EffectCompleted || r.stderr != "" {
		t.Fatalf("apply = %+v %v %q", r.result, r.err, r.stderr)
	}
	if h.read("a.txt") != "one\ntwo\nthree\nfour\n" || h.read("c.txt") != "c\n" || !h.absent("sub/b.txt") {
		t.Fatal("work tree does not hold the patch")
	}
	if staged := h.git("diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("plain apply staged %q", staged)
	}
	h.clean()
	h.write("a.txt", "changed\n")
	r = h.apply(sample, "-v")
	if r.result.Status != 1 || r.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("partial apply = %+v %v", r.result, r.err)
	}
	if !h.absent("c.txt") || h.read("sub/b.txt") != "bee\n" {
		t.Fatal("a failing section let other sections land")
	}
	if !strings.HasPrefix(r.stderr, "Checking patch a.txt...\nerror: while searching for:\none\ntwo\nthree\n\nerror: patch failed: a.txt:1\n") {
		t.Fatalf("verbose stderr = %q", r.stderr)
	}
	// Breaking only the final section (sub/b.txt) must still prevent earlier
	// sections (a.txt modification and c.txt creation) from landing.
	h.clean()
	h.write("sub/b.txt", "changed final\n")
	r = h.apply(sample, "-v")
	if r.result.Status != 1 || r.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("final-section failure = %+v %v", r.result, r.err)
	}
	if h.read("a.txt") != "one\ntwo\nthree\n" || !h.absent("c.txt") || h.read("sub/b.txt") != "changed final\n" {
		t.Fatalf("earlier sections landed despite final-section failure: a=%q c_absent=%v b=%q", h.read("a.txt"), h.absent("c.txt"), h.read("sub/b.txt"))
	}
}

func TestApplyCheckAndPatchDryRunReportTheSameHunks(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.clean()
	h.write("a.txt", "one\ntwo\nTHREE\n")
	prefix, _, _ := strings.Cut(sample, "diff --git a/c.txt")
	diff := strings.Replace(prefix, "@@ -1,3 +1,4 @@\n one\n two\n three\n+four\n", "@@ -1,2 +1,2 @@\n-one\n+ONE\n two\n@@ -2,2 +2,3 @@\n two\n three\n+four\n", 1)
	check := h.apply(diff, "--check")
	if check.result.Status != 1 || check.result.EffectCertainty != toolcontract.EffectNone || h.read("a.txt") != "one\ntwo\nTHREE\n" {
		t.Fatalf("--check = %+v, a.txt=%q", check.result, h.read("a.txt"))
	}
	dry := h.patch(diff, "--dry-run", "-p1", "-F", "0")
	if dry.result.Status != 1 || h.read("a.txt") != "one\ntwo\nTHREE\n" {
		t.Fatalf("patch --dry-run = %+v %v", dry.result, dry.err)
	}
	if check.result.Evidence.Kind != patchapply.EvidenceKind || check.result.Evidence != dry.result.Evidence {
		t.Fatalf("outcomes differ:\ngit apply --check %+v\npatch --dry-run   %+v", check.result.Evidence, dry.result.Evidence)
	}
	var evidence struct {
		Failed []patchapply.Failure `json:"failed"`
	}
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(check.result.Evidence.EvidenceRef), &evidence))
	if len(evidence.Failed) != 1 || evidence.Failed[0].Hunk != 2 || evidence.Failed[0].File != "a.txt" {
		t.Fatalf("evidence = %s", check.result.Evidence.EvidenceRef)
	}
}

// patch runs the patch utility on the same staged publication.
func (h *harness) patch(stdin string, words ...string) run {
	h.t.Helper()
	inv := toolcontract.OperationInvocation{Kind: toolcontract.ProgramChildInvocation, Identity: toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "n1", ExecutionID: uuid.NewString()},
		ActorID: "actor", SessionID: "s1", Scope: toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: "p1", RootID: "r1"},
		SourceUnitID: "program", Span: toolcontract.SourceSpan{Line: 1, Column: 1}, CatalogDigest: toolcontract.LanguageCatalogDigest()}
	words = append([]string{"patch"}, words...)
	argv := make(commandprogram.Fields, len(words))
	for i, word := range words {
		argv[i] = commandprogram.Field{Value: word, Span: inv.Span}
	}
	statement := commandsurface.Statement{SyntaxLocation: commandsurface.SyntaxLocation{ID: commandsurface.NodeID(inv.Identity.NodeID), Span: inv.Span}}
	prepared, err := h.filesystem.Prepare(mutation.Program{Paths: h.paths}, commandprogram.OperationRequest{Invocation: inv, OperationID: "patch", Statement: statement, Argv: argv})
	testutil.FailErr(h.t, "prepare patch", err)
	var stdout, stderr bytes.Buffer
	result, err := prepared.InvokeOwner(h.t.Context(), h.tc, commandprogram.Streams{Input: io.NopCloser(strings.NewReader(stdin)), Output: &stdout, Error: &stderr})
	return run{stdout: stdout.String(), stderr: stderr.String(), result: result, err: err}
}

func TestApplyReverseUndoesTheApplication(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.clean()
	if r := h.apply(sample); r.result.Status != 0 {
		t.Fatalf("forward = %+v %q", r.result, r.stderr)
	}
	r := h.apply(sample, "-R")
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("reverse = %+v %v %q", r.result, r.err, r.stderr)
	}
	if status := h.git("status", "--porcelain"); status != "" {
		t.Fatalf("reverse left %q", status)
	}
}

func TestApplyIndexStagesExactlyThePatchedPaths(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.git("checkout", "-q", "--", "a.txt")
	r := h.apply(sample, "--index")
	if r.err != nil || r.result.Status != 0 || r.result.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("--index = %+v %v %q", r.result, r.err, r.stderr)
	}
	if staged := h.git("diff", "--cached", "--name-status"); staged != "M\ta.txt\nA\tc.txt\nA\tstaged.txt\nD\tsub/b.txt\n" {
		t.Fatalf("index = %q", staged)
	}
	if h.git("show", ":a.txt") != h.read("a.txt") || h.git("show", ":staged.txt") != "s\n" {
		t.Fatal("index content differs from the patched work tree or lost unrelated staged work")
	}
	if got := sessionStaged(h.owners, h.tc.ChatSessionID(), h.root); strings.Join(got, ",") != "a.txt,c.txt,sub/b.txt" {
		t.Fatalf("session staged = %v", got)
	}

	h.clean()
	h.write("a.txt", "one\ntwo\nthree\n\n")
	r = h.apply(sample, "--index")
	if r.result.Status != 1 || r.stderr != "error: a.txt: does not match index\n" || !h.absent("c.txt") {
		t.Fatalf("mismatch = %+v %q", r.result, r.stderr)
	}
}

func TestApplyCachedChangesOnlyTheIndex(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	r := h.apply(sample, "--cached")
	if r.err != nil || r.result.Status != 0 {
		t.Fatalf("--cached = %+v %v %q", r.result, r.err, r.stderr)
	}
	if h.git("show", ":a.txt") != "one\ntwo\nthree\nfour\n" || h.git("show", ":c.txt") != "c\n" || h.git("ls-files", "sub/b.txt") != "" {
		t.Fatal("index does not hold the patch")
	}
	if h.read("a.txt") != "one\nTWO\nthree\n" || !h.absent("c.txt") || h.read("sub/b.txt") != "bee\n" {
		t.Fatal("--cached changed the work tree")
	}
	r = h.apply(sample, "--cached")
	if r.result.Status != 1 || !strings.Contains(r.stderr, "error: c.txt: already exists in index\n") || !strings.Contains(r.stderr, "error: sub/b.txt: does not exist in index\n") {
		t.Fatalf("second --cached = %+v %q", r.result, r.stderr)
	}
}

func TestApplyThreeWayReportsConflictsAndTheIndexState(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.clean()
	base := h.git("rev-parse", "HEAD:a.txt")
	diff := "diff --git a/a.txt b/a.txt\nindex " + strings.TrimSpace(base)[:7] + "..1111111 100644\n--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,3 @@\n one\n-two\n+deux\n three\n"
	h.write("a.txt", "one\nzwei\nthree\n")
	h.git("commit", "-q", "-am", "zwei")
	r := h.apply(diff, "--3way")
	if r.err != nil || r.result.Status != 1 || r.result.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("--3way = %+v %v %q", r.result, r.err, r.stderr)
	}
	if r.stderr != "Applied patch to 'a.txt' with conflicts.\nU a.txt\n" {
		t.Fatalf("stderr = %q", r.stderr)
	}
	if h.read("a.txt") != "one\n<<<<<<< ours\nzwei\n=======\ndeux\n>>>>>>> theirs\nthree\n" {
		t.Fatalf("work tree = %q", h.read("a.txt"))
	}
	for stage, want := range map[string]string{"1": "one\ntwo\nthree\n", "2": "one\nzwei\nthree\n", "3": "one\ndeux\nthree\n"} {
		if got := h.git("show", ":"+stage+":a.txt"); got != want {
			t.Fatalf("stage %s = %q", stage, got)
		}
	}
	if status := h.git("status", "--porcelain"); status != "UU a.txt\n" {
		t.Fatalf("status = %q", status)
	}

	h.clean()
	h.write("a.txt", "one\ntwo\nthree\nfour\n")
	h.git("commit", "-q", "-am", "four")
	r = h.apply(strings.Replace(diff, "@@ -1,3 +1,3 @@\n one\n-two\n+deux\n three\n", "@@ -1,2 +1,2 @@\n-one\n+uno\n two\n", 1), "-3")
	if r.result.Status != 0 || r.stderr != "Applied patch to 'a.txt' cleanly.\n" || h.read("a.txt") != "uno\ntwo\nthree\nfour\n" || h.git("show", ":a.txt") != "uno\ntwo\nthree\nfour\n" {
		t.Fatalf("clean three-way = %+v %q %q", r.result, r.stderr, h.read("a.txt"))
	}
}

func TestApplyBinaryPatches(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.clean()
	data := make([]byte, 2048)
	for i := range data {
		data[i] = byte((i * 7) % 251)
	}
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(h.root, "d.bin"), data, 0o644))
	h.git("add", "d.bin")
	h.git("commit", "-q", "-m", "binary")
	changed := append([]byte(nil), data...)
	changed[100], changed[1500] = 255, 0
	testutil.FailErr(t, "change", os.WriteFile(filepath.Join(h.root, "d.bin"), changed, 0o644))
	h.write("n.bin", "\x00\x01\x02\x03")
	h.git("add", "-A")
	diff := h.git("diff", "--cached", "--binary")
	if !strings.Contains(diff, "delta ") || !strings.Contains(diff, "literal ") {
		t.Fatalf("fixture lacks delta or literal hunks:\n%s", diff)
	}
	h.git("reset", "-q", "--hard")
	r := h.apply(diff)
	if r.err != nil || r.result.Status != 0 || h.read("d.bin") != string(changed) || h.read("n.bin") != "\x00\x01\x02\x03" {
		t.Fatalf("binary apply = %+v %v %q", r.result, r.err, r.stderr)
	}
	if r := h.apply(diff, "-R"); r.result.Status != 0 || h.read("d.bin") != string(data) || !h.absent("n.bin") {
		t.Fatalf("binary reverse = %+v %q", r.result, r.stderr)
	}
	p := h.patch(diff, "-p1")
	if reject := toolrejection.AsToolReject(p.err); reject == nil || reject.Code != policycode.CommandNativeFormUnsupported || h.read("d.bin") != string(data) {
		t.Fatalf("patch on a binary patch = %+v %v", p.result, p.err)
	}
}

func TestApplyStaleWorkTreeFileRefusesWithTheRevisionCode(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.clean()
	h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			if strings.HasSuffix(change.Path, "a.txt") {
				return os.WriteFile(filepath.Join(h.root, "a.txt"), []byte("edited by the user\n"), 0o644)
			}
		}
		return nil
	}
	r := h.apply(sample)
	if reject := toolrejection.AsToolReject(r.err); reject == nil || reject.Code != policycode.CommandRevisionConflict || r.result.StopCode != policycode.CommandRevisionConflict {
		t.Fatalf("stale = %+v %v", r.result, r.err)
	}
	if h.read("a.txt") != "edited by the user\n" {
		t.Fatalf("a.txt = %q", h.read("a.txt"))
	}
}

func TestApplyOptionsAndDiagnosticsFollowGit(t *testing.T) {
	t.Parallel()
	trailing := "--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,3 @@\n one\n-two\n+two \n three\n"
	cases := []struct {
		name           string
		stdin          string
		words          []string
		status         int
		stdout, stderr string
		file, content  string
		extraFiles     map[string]string
	}{
		{name: "whitespace warn", stdin: trailing, stderr: "<stdin>:6: trailing whitespace.\ntwo \nwarning: 1 line adds whitespace errors.\n", file: "a.txt", content: "one\ntwo \nthree\n"},
		{name: "whitespace nowarn", stdin: trailing, words: []string{"--whitespace=nowarn"}, file: "a.txt", content: "one\ntwo \nthree\n"},
		{name: "whitespace fix", stdin: trailing, words: []string{"--whitespace=fix"}, stderr: "<stdin>:6: trailing whitespace.\ntwo \nwarning: 1 line applied after fixing whitespace errors.\n", file: "a.txt", content: "one\ntwo\nthree\n"},
		{name: "whitespace error", stdin: trailing, words: []string{"--whitespace=error"}, status: 128, stderr: "<stdin>:6: trailing whitespace.\ntwo \nerror: 1 line adds whitespace errors.\n", file: "a.txt", content: "one\ntwo\nthree\n"},
		{name: "check is quiet about whitespace", stdin: trailing, words: []string{"--check"}, file: "a.txt", content: "one\ntwo\nthree\n"},
		{name: "include", stdin: sample, words: []string{"--include=c.*"}, file: "a.txt", content: "one\ntwo\nthree\n", extraFiles: map[string]string{"c.txt": "c\n", "sub/b.txt": "bee\n"}},
		{name: "exclude", stdin: sample, words: []string{"--exclude=*.txt", "--include=c.txt"}, file: "c.txt", content: "", extraFiles: map[string]string{"a.txt": "one\ntwo\nthree\n", "sub/b.txt": "bee\n"}},
		{name: "exclude subdir keeps others", stdin: sample, words: []string{"--exclude=sub/*"}, file: "a.txt", content: "one\ntwo\nthree\nfour\n", extraFiles: map[string]string{"c.txt": "c\n", "sub/b.txt": "bee\n"}},
		{name: "directory", stdin: "--- a/b.txt\n+++ b/b.txt\n@@ -1 +1 @@\n-bee\n+BEE\n", words: []string{"--directory=sub"}, file: "sub/b.txt", content: "BEE\n"},
		{name: "strip zero", stdin: "--- sub/b.txt\n+++ sub/b.txt\n@@ -1 +1 @@\n-bee\n+BEE\n", words: []string{"-p0"}, file: "sub/b.txt", content: "BEE\n"},
		{name: "verbose", stdin: "--- a/sub/b.txt\n+++ b/sub/b.txt\n@@ -1 +1 @@\n-bee\n+BEE\n", words: []string{"-v"}, stderr: "Checking patch sub/b.txt...\nApplied patch sub/b.txt cleanly.\n", file: "sub/b.txt", content: "BEE\n"},
		{name: "no patch", stdin: "prose only\n", status: 128, stderr: "error: No valid patches in input (allow with \"--allow-empty\")\n"},
		{name: "missing file", stdin: "--- a/nope.txt\n+++ b/nope.txt\n@@ -1 +1 @@\n-a\n+b\n", status: 1, stderr: "error: nope.txt: No such file or directory\n"},
		{name: "creation over an existing file", stdin: "--- /dev/null\n+++ b/a.txt\n@@ -0,0 +1 @@\n+x\n", status: 1, stderr: "error: a.txt: already exists in working directory\n"},
		{name: "removal leaves content", stdin: "--- a/a.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-one\n", status: 1, stderr: "error: removal patch leaves file contents\nerror: a.txt: patch does not apply\n", file: "a.txt", content: "one\ntwo\nthree\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			h.clean()
			r := h.apply(tc.stdin, tc.words...)
			if r.err != nil || r.result.Status != tc.status || r.stdout != tc.stdout || r.stderr != tc.stderr {
				t.Fatalf("status=%d err=%v stdout=%q stderr=%q", r.result.Status, r.err, r.stdout, r.stderr)
			}
			if tc.file != "" && tc.content == "" && !h.absent(tc.file) {
				t.Fatalf("%s exists", tc.file)
			}
			if tc.file != "" && tc.content != "" && h.read(tc.file) != tc.content {
				t.Fatalf("%s = %q", tc.file, h.read(tc.file))
			}
			for extraPath, wantContent := range tc.extraFiles {
				if wantContent == "" {
					if !h.absent(extraPath) {
						t.Fatalf("%s exists", extraPath)
					}
				} else if got := h.read(extraPath); got != wantContent {
					t.Fatalf("%s = %q, want %q", extraPath, got, wantContent)
				}
			}
		})
	}
	h := newApplyHarness(t)
	for _, words := range [][]string{{"--index", "--cached"}, {"--reject"}, {"--unidiff-zero"}} {
		if reject := toolrejection.AsToolReject(h.apply(sample, words...).err); reject == nil {
			t.Fatalf("%v accepted", words)
		}
	}
	h.filesystem = nil
	if reject := toolrejection.AsToolReject(h.apply(sample).err); reject == nil || reject.Code != policycode.CommandPlatformUnavailable {
		t.Fatal("git apply ran without the staged publication")
	}
}

// A symbolic link patch is a form the native apply does not write.
func TestApplyRefusesSymbolicLinkPatches(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	link := "diff --git a/l b/l\nnew file mode 120000\nindex 0000000..2e65efe\n--- /dev/null\n+++ b/l\n@@ -0,0 +1 @@\n+a.txt\n\\ No newline at end of file\n"
	r := h.apply(link)
	if reject := toolrejection.AsToolReject(r.err); reject == nil || reject.Code != policycode.CommandNativeFormUnsupported || r.result.StopCode != policycode.CommandNativeFormUnsupported || !h.absent("l") {
		t.Fatalf("symlink patch = %+v %v", r.result, r.err)
	}
}

// A patch stream past its byte limit refuses with the limit code.
func TestReadBoundedRefusesAStreamPastItsLimit(t *testing.T) {
	const maximum = 8
	for size, want := range map[int]policycode.Code{maximum: {}, maximum + 1: policycode.CommandLimitExceeded} {
		data, err := readBounded(strings.NewReader(strings.Repeat("x", size)), maximum)
		reject := toolrejection.AsToolReject(err)
		got := policycode.Code{}
		if reject != nil {
			got = reject.Code
		}
		if got != want || (want.IsZero() && len(data) != size) {
			t.Fatalf("size %d: code %v, %d bytes; want %v", size, got, len(data), want)
		}
	}
}

// A canceled Git command settles as interrupted with no stop code, whatever
// refusal wraps the cancellation.
func TestSettleProjectsCancellationAsInterrupted(t *testing.T) {
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		result, _ := settle(0, err, "git status")
		if result.Status != 130 || result.Terminal != toolcontract.ProducerInterrupted || !result.StopCode.IsZero() {
			t.Fatalf("%v: result = %+v", err, result)
		}
	}
}

func stageIndexBlob(t *testing.T, ctx context.Context, root, path, content string) {
	t.Helper()
	out, code, err := gitexec.Run(ctx, root, []string{"hash-object", "-w", "--stdin"}, gitexec.Opts{Input: []byte(content)})
	testutil.FailErr(t, "hash-object", err)
	if code != 0 {
		t.Fatalf("hash-object code=%d out=%s", code, out)
	}
	oid := strings.TrimSpace(string(out))
	out, code, err = gitexec.Run(ctx, root, []string{"update-index", "--add", "--cacheinfo", "100644," + oid + "," + path}, gitexec.Opts{})
	testutil.FailErr(t, "update-index", err)
	if code != 0 {
		t.Fatalf("update-index code=%d out=%s", code, out)
	}
}

func TestApplyIndexRefusesClobberingConcurrentlyStagedEntry(t *testing.T) {
	t.Run("before_files_written", func(t *testing.T) {
		h := newApplyHarness(t)
		testutil.FailErr(t, "seed c.txt", os.WriteFile(filepath.Join(h.root, "c.txt"), []byte("base\n"), 0o644))
		cmd := exec.CommandContext(t.Context(), "git", "add", "c.txt")
		cmd.Dir = h.root
		testutil.FailErr(t, "git add c.txt", cmd.Run())

		patch := "diff --git a/c.txt b/c.txt\n--- a/c.txt\n+++ b/c.txt\n@@ -1 +1 @@\n-base\n+patched\n"
		// Stage concurrently during worktree file review (before the file is written).
		raced := false
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			if !raced {
				raced = true
				stageIndexBlob(t, ctx, h.root, "c.txt", "concurrently staged before write\n")
			}
			return nil
		}
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
			t.Fatalf("want repository_changed_during_review refusal, got status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if got := h.read("c.txt"); got != "base\n" {
			t.Fatalf("worktree file modified despite pre-write index conflict: got %q, want %q", got, "base\n")
		}
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":c.txt"}, gitexec.Opts{})
		testutil.FailErr(t, "git show :c.txt", err)
		if code != 0 || string(out) != "concurrently staged before write\n" {
			t.Fatalf("concurrently staged index entry lost: code=%d content=%q", code, string(out))
		}
	})

	t.Run("during_index_review", func(t *testing.T) {
		h := newApplyHarness(t)
		testutil.FailErr(t, "seed d.txt", os.WriteFile(filepath.Join(h.root, "d.txt"), []byte("base\n"), 0o644))
		cmd := exec.CommandContext(t.Context(), "git", "add", "d.txt")
		cmd.Dir = h.root
		testutil.FailErr(t, "git add d.txt", cmd.Run())

		patch := "diff --git a/d.txt b/d.txt\n--- a/d.txt\n+++ b/d.txt\n@@ -1 +1 @@\n-base\n+patched\n"
		// Let the first review (worktree file) pass; stage concurrently during the second review (index stage).
		reviews := 0
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			reviews++
			if reviews == 2 {
				stageIndexBlob(t, ctx, h.root, "d.txt", "concurrently staged during index review\n")
			}
			return nil
		}
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
			t.Fatalf("want repository_changed_during_review refusal, got status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if !strings.Contains(r.stderr, "working tree files were written, but the index was not updated") {
			t.Fatalf("stderr %q does not state that working tree files were written while the index was not updated", r.stderr)
		}
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":d.txt"}, gitexec.Opts{})
		testutil.FailErr(t, "git show :d.txt", err)
		if code != 0 || string(out) != "concurrently staged during index review\n" {
			t.Fatalf("concurrently staged index entry lost: code=%d content=%q", code, string(out))
		}
	})

	t.Run("rename_target_staged_concurrently", func(t *testing.T) {
		h := newApplyHarness(t)
		testutil.FailErr(t, "seed old.txt", os.WriteFile(filepath.Join(h.root, "old.txt"), []byte("base\n"), 0o644))
		cmd := exec.CommandContext(t.Context(), "git", "add", "old.txt")
		cmd.Dir = h.root
		testutil.FailErr(t, "git add old.txt", cmd.Run())

		patch := "diff --git a/old.txt b/renamed.txt\nsimilarity index 100%\nrename from old.txt\nrename to renamed.txt\n"
		raced := false
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			if !raced {
				raced = true
				stageIndexBlob(t, ctx, h.root, "renamed.txt", "concurrently staged target\n")
			}
			return nil
		}
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
			t.Fatalf("want repository_changed_during_review refusal for rename target, got status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":renamed.txt"}, gitexec.Opts{})
		testutil.FailErr(t, "git show :renamed.txt", err)
		if code != 0 || string(out) != "concurrently staged target\n" {
			t.Fatalf("concurrently staged rename target lost: code=%d content=%q", code, string(out))
		}
	})

	t.Run("second_file_staged_during_review", func(t *testing.T) {
		h := newApplyHarness(t)
		testutil.FailErr(t, "seed f1.txt", os.WriteFile(filepath.Join(h.root, "f1.txt"), []byte("one\n"), 0o644))
		testutil.FailErr(t, "seed f2.txt", os.WriteFile(filepath.Join(h.root, "f2.txt"), []byte("two\n"), 0o644))
		cmd := exec.CommandContext(t.Context(), "git", "add", "f1.txt", "f2.txt")
		cmd.Dir = h.root
		testutil.FailErr(t, "git add f1.txt f2.txt", cmd.Run())

		patch := "diff --git a/f1.txt b/f1.txt\n--- a/f1.txt\n+++ b/f1.txt\n@@ -1 +1 @@\n-one\n+ONE\n" +
			"diff --git a/f2.txt b/f2.txt\n--- a/f2.txt\n+++ b/f2.txt\n@@ -1 +1 @@\n-two\n+TWO\n"
		reviews := 0
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			reviews++
			if reviews == 2 {
				stageIndexBlob(t, ctx, h.root, "f2.txt", "concurrently staged second file\n")
			}
			return nil
		}
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["reason"] != "repository_changed_during_review" {
			t.Fatalf("want repository_changed_during_review refusal on second file, got status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
		}
		if !strings.Contains(r.stderr, "working tree files were written, but the index was not updated") {
			t.Fatalf("stderr %q does not state that working tree files were written while the index was not updated", r.stderr)
		}
		if got := h.read("f1.txt"); got != "ONE\n" {
			t.Fatalf("first file f1.txt = %q, want %q", got, "ONE\n")
		}
		if got := h.read("f2.txt"); got != "two\n" {
			t.Fatalf("second file f2.txt = %q, want %q", got, "two\n")
		}
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"show", ":f2.txt"}, gitexec.Opts{})
		testutil.FailErr(t, "git show :f2.txt", err)
		if code != 0 || string(out) != "concurrently staged second file\n" {
			t.Fatalf("concurrently staged f2.txt lost: code=%d content=%q", code, string(out))
		}
	})
}

func TestApplyIndexRefusesConflictedPathBeforeWritingWorkTree(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	testutil.FailErr(t, "seed c.txt", os.WriteFile(filepath.Join(h.root, "c.txt"), []byte("base\n"), 0o644))
	h.git("add", "c.txt")

	// Seed conflict.txt as an unmerged path (stages 1, 2, 3) in the index.
	var info bytes.Buffer
	for stage, body := range map[int]string{1: "base\n", 2: "ours\n", 3: "theirs\n"} {
		out, code, err := gitexec.Run(t.Context(), h.root, []string{"hash-object", "-w", "--stdin"}, gitexec.Opts{Input: []byte(body)})
		testutil.FailErr(t, "hash-object", err)
		if code != 0 {
			t.Fatalf("hash-object code=%d out=%s", code, out)
		}
		info.WriteString("100644 " + strings.TrimSpace(string(out)) + " " + string(rune('0'+stage)) + "\tconflict.txt\x00")
	}
	out, code, err := gitexec.Run(t.Context(), h.root, []string{"update-index", "-z", "--index-info"}, gitexec.Opts{Input: info.Bytes()})
	testutil.FailErr(t, "update-index conflict", err)
	if code != 0 {
		t.Fatalf("update-index code=%d out=%s", code, out)
	}

	// Patch modifies c.txt AND creates conflict.txt (which is unmerged in the index).
	patch := "diff --git a/c.txt b/c.txt\n--- a/c.txt\n+++ b/c.txt\n@@ -1 +1 @@\n-base\n+patched\n" +
		"diff --git a/conflict.txt b/conflict.txt\nnew file mode 100644\n--- /dev/null\n+++ b/conflict.txt\n@@ -0,0 +1 @@\n+fresh\n"
	reviewCalled := false
	h.tc.Files.FileChangeReview = func(_ context.Context, _ []tools.FileChange) error {
		reviewCalled = true
		return nil
	}
	h.stdin = patch
	r := h.exec("git", "apply", "--index")
	h.stdin = ""
	if r.err != nil || r.result.Status != 1 {
		t.Fatalf("git apply --index on conflicted path: status=%d err=%v stderr=%q", r.result.Status, r.err, r.stderr)
	}
	if reviewCalled {
		t.Fatal("FileChangeReview was called; conflicted path must be refused before publishing work tree files")
	}
	if !strings.Contains(r.stderr, "conflict.txt") || !strings.Contains(r.stderr, "unmerged") {
		t.Fatalf("stderr = %q, want unmerged refusal for conflict.txt", r.stderr)
	}
	if got := h.read("c.txt"); got != "base\n" {
		t.Fatalf("worktree c.txt was modified before refusing conflicted path: got %q, want %q", got, "base\n")
	}
}

func TestApplyIndexFileFolderReplacementAndForeignStage(t *testing.T) {
	t.Parallel()
	t.Run("new_file_replaces_tracked_folder", func(t *testing.T) {
		t.Parallel()
		h := newApplyHarness(t)
		h.write("d/a", "nested\n")
		h.git("add", "--", "d/a")
		testutil.FailErr(t, "remove worktree d", os.RemoveAll(filepath.Join(h.root, "d")))

		var indexChanges []tools.FileChange
		h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			for _, ch := range changes {
				if ch.Preview.Target == tools.FileChangeTargetIndex {
					indexChanges = append(indexChanges, ch)
				}
			}
			return nil
		}
		patch := "diff --git a/d b/d\nnew file mode 100644\n--- /dev/null\n+++ b/d\n@@ -0,0 +1 @@\n+file-at-d\n"
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		testutil.FailErr(t, "git apply --index file replacing folder", r.err)
		if r.result.Status != 0 {
			t.Fatalf("status=%d stderr=%q", r.result.Status, r.stderr)
		}
		if h.read("d") != "file-at-d\n" {
			t.Fatalf("worktree d = %q, want file-at-d\\n", h.read("d"))
		}
		if got := h.git("show", ":d"); got != "file-at-d\n" {
			t.Fatalf("index :d = %q, want file-at-d\\n", got)
		}
		if rem := h.git("ls-files", "--", "d/a"); rem != "" {
			t.Fatalf("d/a still in index: %q", rem)
		}
		sawVanished := false
		for _, ch := range indexChanges {
			if filepath.ToSlash(ch.Preview.Path) == "d/a" || strings.HasSuffix(filepath.ToSlash(ch.Path), "/d/a") {
				if ch.Preview.Operation == "delete" {
					sawVanished = true
				}
			}
		}
		if !sawVanished {
			t.Fatalf("vanished d/a not shown for approval: %+v", indexChanges)
		}
	})

	t.Run("new_child_replaces_tracked_file", func(t *testing.T) {
		t.Parallel()
		h := newApplyHarness(t)
		h.write("d", "tracked-file\n")
		h.git("add", "--", "d")
		testutil.FailErr(t, "remove worktree file d", os.Remove(filepath.Join(h.root, "d")))
		testutil.FailErr(t, "mkdir worktree d", os.MkdirAll(filepath.Join(h.root, "d"), 0o755))

		var indexChanges []tools.FileChange
		h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			for _, ch := range changes {
				if ch.Preview.Target == tools.FileChangeTargetIndex {
					indexChanges = append(indexChanges, ch)
				}
			}
			return nil
		}
		patch := "diff --git a/d/a b/d/a\nnew file mode 100644\n--- /dev/null\n+++ b/d/a\n@@ -0,0 +1 @@\n+child-at-d-a\n"
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		testutil.FailErr(t, "git apply --index child replacing file", r.err)
		if r.result.Status != 0 {
			t.Fatalf("status=%d stderr=%q", r.result.Status, r.stderr)
		}
		if h.read("d/a") != "child-at-d-a\n" {
			t.Fatalf("worktree d/a = %q, want child-at-d-a\\n", h.read("d/a"))
		}
		if got := h.git("show", ":d/a"); got != "child-at-d-a\n" {
			t.Fatalf("index :d/a = %q, want child-at-d-a\\n", got)
		}
		if rem := h.git("ls-files", "--", "d"); strings.Contains(rem, "\nd\n") || rem == "d\n" {
			t.Fatalf("old parent file d still in index: %q", rem)
		}
		sawVanished := false
		for _, ch := range indexChanges {
			if filepath.ToSlash(ch.Preview.Path) == "d" || strings.HasSuffix(filepath.ToSlash(ch.Path), "/d") {
				if ch.Preview.Operation == "delete" {
					sawVanished = true
				}
			}
		}
		if !sawVanished {
			t.Fatalf("vanished parent file d not shown for approval: %+v", indexChanges)
		}
	})

	t.Run("foreign_stage_between_read_and_stage_reports_next_step", func(t *testing.T) {
		t.Parallel()
		h := newApplyHarness(t)
		h.write("e.txt", "base\n")
		h.git("add", "--", "e.txt")

		reviews := 0
		h.tc.Files.FileChangeReview = func(ctx context.Context, _ []tools.FileChange) error {
			reviews++
			if reviews == 2 {
				stageIndexBlob(t, ctx, h.root, "e.txt", "foreign-staged-apply\n")
			}
			return nil
		}
		patch := "diff --git a/e.txt b/e.txt\n--- a/e.txt\n+++ b/e.txt\n@@ -1 +1 @@\n-base\n+patched\n"
		h.stdin = patch
		r := h.exec("git", "apply", "--index")
		h.stdin = ""
		if r.err == nil && r.result.Status == 0 {
			t.Fatalf("git apply --index succeeded over foreign staged change: stderr=%q", r.stderr)
		}
		if got := h.git("show", ":e.txt"); got != "foreign-staged-apply\n" {
			t.Fatalf("foreign staged e.txt lost: got %q", got)
		}
		if !strings.Contains(r.stderr, "working tree files were written, but the index was not updated") {
			t.Fatalf("stderr = %q, want working-tree-written warning", r.stderr)
		}
		if !strings.Contains(r.stderr, "git add -A --") || strings.Contains(r.stderr, "git restore") {
			t.Fatalf("stderr = %q, want git add -A -- without git restore", r.stderr)
		}
	})
}
