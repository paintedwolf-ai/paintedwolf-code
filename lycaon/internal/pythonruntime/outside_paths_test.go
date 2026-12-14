package pythonruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func TestRefusingRootFSPreAndPostActivation(t *testing.T) {
	t.Parallel()

	gate := NewViewGate()
	rec := NewOutsidePathRecorder(gate)
	root := newRefusingRootFS(rec)

	// Pre-activation: preopen directory metadata succeeds without enumeration or recording.
	if st, errno := root.Stat("."); errno != 0 || !st.Mode.IsDir() {
		t.Fatalf("pre-activation Stat(.): st=%+v errno=%v", st, errno)
	}
	if st, errno := root.Lstat("."); errno != 0 || !st.Mode.IsDir() {
		t.Fatalf("pre-activation Lstat(.): st=%+v errno=%v", st, errno)
	}
	dir, errno := root.OpenFile(".", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("pre-activation OpenFile(.): errno=%v", errno)
	}
	if _, rerr := dir.Readdir(-1); rerr != experimentalsys.EACCES {
		t.Fatalf("pre-activation Readdir(.): got %v, want EACCES", rerr)
	}
	_ = dir.Close()

	// Pre-activation startup probes return ENOENT/EACCES with zero recorded observations.
	if _, errno := root.OpenFile("etc/passwd", experimentalsys.O_RDONLY, 0); errno != experimentalsys.ENOENT {
		t.Fatalf("pre-activation OpenFile(etc/passwd): got %v, want ENOENT", errno)
	}
	if _, errno := root.OpenFile("etc/passwd", experimentalsys.O_WRONLY, 0); errno != experimentalsys.EACCES {
		t.Fatalf("pre-activation write OpenFile: got %v, want EACCES", errno)
	}
	if _, errno := root.Stat("etc/passwd"); errno != experimentalsys.ENOENT {
		t.Fatalf("pre-activation Stat(etc/passwd): got %v, want ENOENT", errno)
	}
	if _, errno := root.Lstat("etc/passwd"); errno != experimentalsys.ENOENT {
		t.Fatalf("pre-activation Lstat(etc/passwd): got %v, want ENOENT", errno)
	}
	if _, errno := root.Readlink("etc/passwd"); errno != experimentalsys.ENOENT {
		t.Fatalf("pre-activation Readlink: got %v, want ENOENT", errno)
	}
	if errno := root.Mkdir("tmp/dir", 0o755); errno != experimentalsys.EACCES {
		t.Fatalf("pre-activation Mkdir: got %v, want EACCES", errno)
	}
	if got := rec.Summary(); got != nil {
		t.Fatalf("expected zero pre-activation observations, got %+v", got)
	}

	// Activate through the single ViewGate handover.
	if !gate.Activate() {
		t.Fatal("first ViewGate.Activate must succeed")
	}

	// Post-activation metadata misses return ENOENT and record; open/enum/readlink/mutations return EACCES and record.
	if _, errno := root.OpenFile("etc/passwd", experimentalsys.O_RDONLY, 0); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation OpenFile: got %v, want EACCES", errno)
	}
	if _, errno := root.Stat("var/log/app.log"); errno != experimentalsys.ENOENT {
		t.Fatalf("post-activation Stat: got %v, want ENOENT", errno)
	}
	if _, errno := root.Lstat("opt/link"); errno != experimentalsys.ENOENT {
		t.Fatalf("post-activation Lstat: got %v, want ENOENT", errno)
	}
	if errno := root.Mkdir("srv/new", 0o755); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation Mkdir: got %v, want EACCES", errno)
	}
	if errno := root.Unlink("srv/old"); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation Unlink: got %v, want EACCES", errno)
	}
	if errno := root.Rmdir("srv/dir"); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation Rmdir: got %v, want EACCES", errno)
	}
	if errno := root.Rename("a/src", "a/dst"); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation Rename: got %v, want EACCES", errno)
	}
	if _, errno := root.Readlink("b/sym"); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation Readlink: got %v, want EACCES", errno)
	}
	if errno := root.Symlink("target", "c/newlink"); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation Symlink: got %v, want EACCES", errno)
	}
	if errno := root.Link("d/old", "d/new"); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation Link: got %v, want EACCES", errno)
	}
	if errno := root.Utimens("e/time", 0, 0); errno != experimentalsys.EACCES {
		t.Fatalf("post-activation Utimens: got %v, want EACCES", errno)
	}

	// Post-activation Readdir on a pre-opened directory handle also refuses and records.
	if _, rerr := dir.Readdir(-1); rerr != experimentalsys.EACCES {
		t.Fatalf("post-activation Readdir(.): got %v, want EACCES", rerr)
	}

	summary := rec.Summary()
	if summary == nil {
		t.Fatal("expected non-nil summary after post-activation denials")
	}
	if summary.Attempts != 12 {
		t.Fatalf("attempts = %d, want 12", summary.Attempts)
	}
	if len(summary.Samples) != MaxOutsidePathSamples {
		t.Fatalf("samples len = %d, want %d", len(summary.Samples), MaxOutsidePathSamples)
	}
	wantFirst := []string{
		"/etc/passwd",
		"/var/log/app.log",
		"/opt/link",
		"/srv/new",
		"/srv/old",
		"/srv/dir",
		"/a/src",
		"/b/sym",
	}
	for i, want := range wantFirst {
		if summary.Samples[i].Path != want {
			t.Fatalf("sample[%d] = %q, want %q", i, summary.Samples[i].Path, want)
		}
		if summary.Samples[i].PathID != sha256.Sum256([]byte(want)) {
			t.Fatalf("sample[%d] digest mismatch", i)
		}
	}

	// Repeated operations after the 8-sample cap still increment Attempts.
	_, _ = root.OpenFile("etc/passwd", experimentalsys.O_RDONLY, 0)
	_, _ = root.OpenFile("z/extra", experimentalsys.O_RDONLY, 0)
	summary = rec.Summary()
	if summary.Attempts != 14 {
		t.Fatalf("attempts after repeats = %d, want 14", summary.Attempts)
	}
	if len(summary.Samples) != MaxOutsidePathSamples {
		t.Fatalf("samples len after repeats = %d, want %d", len(summary.Samples), MaxOutsidePathSamples)
	}

	// Subsequent Activate() calls cannot reset observations.
	if gate.Activate() {
		t.Fatal("second ViewGate.Activate must return false")
	}
	if got := rec.Summary(); got == nil || got.Attempts != 14 {
		t.Fatalf("observations altered by second Activate: %+v", got)
	}
}

func TestOutsidePathSummaryMergeAndSaturation(t *testing.T) {
	t.Parallel()

	sample := func(p string) OutsidePathSample {
		return OutsidePathSample{Path: p, PathID: sha256.Sum256([]byte(p))}
	}
	a := &OutsidePathSummary{
		Attempts: MaxOutsidePathAttempts - 1,
		Samples:  []OutsidePathSample{sample("/a"), sample("/b")},
	}
	b := &OutsidePathSummary{
		Attempts: 5,
		Samples:  []OutsidePathSample{sample("/b"), sample("/c")},
	}
	merged := MergeOutsidePathSummaries(a, b)
	if merged == nil {
		t.Fatal("merged summary is nil")
	}
	if merged.Attempts != math.MaxInt32 {
		t.Fatalf("merged attempts = %d, want %d", merged.Attempts, math.MaxInt32)
	}
	if len(merged.Samples) != 3 || merged.Samples[0].Path != "/a" || merged.Samples[1].Path != "/b" || merged.Samples[2].Path != "/c" {
		t.Fatalf("merged samples = %+v, want [/a /b /c]", merged.Samples)
	}

	// Recorder itself saturates at MaxInt32 without overflow.
	gate := NewViewGate()
	gate.Activate()
	rec := NewOutsidePathRecorder(gate)
	rec.attempts = math.MaxInt32
	rec.Record("/overflow")
	if got := rec.Summary(); got == nil || got.Attempts != math.MaxInt32 {
		t.Fatalf("recorder saturation = %+v, want MaxInt32", got)
	}
}

func TestOutsidePathRecorderOverlongWithholdingAndDistinctOmission(t *testing.T) {
	t.Parallel()

	gate := NewViewGate()
	gate.Activate()

	t.Run("overlong_secret_spanning_boundary_withheld_safely", func(t *testing.T) {
		rec := NewOutsidePathRecorder(gate)
		secret := "sk-live-boundary-secret-0123456789ABCDEF"
		overlong := "/" + strings.Repeat("x", maxRetainedRawOutsidePathBytes-10) + secret + "/tail"
		rec.Record(overlong)
		rec.Record(overlong) // repeat must deduplicate by original digest

		got := rec.Summary()
		if got == nil || got.Attempts != 2 || len(got.Samples) != 1 {
			t.Fatalf("unexpected summary for repeated overlong path: %+v", got)
		}
		s := got.Samples[0]
		if !s.Withheld || s.Path != "" {
			t.Fatalf("overlong path must be withheld with empty raw text, got %+v", s)
		}
		if s.PathID != sha256.Sum256([]byte(overlong)) {
			t.Fatal("overlong sample must keep original full-path digest for deduplication")
		}
		if got.HasOmitted {
			t.Fatal("single deduplicated overlong path must not set HasOmitted")
		}
	})

	t.Run("nine_short_distinct_sets_omitted_while_repeats_do_not", func(t *testing.T) {
		recRepeats := NewOutsidePathRecorder(gate)
		for range 3 {
			recRepeats.Record("/a")
			recRepeats.Record("/b")
			recRepeats.Record("/c")
		}
		repSum := recRepeats.Summary()
		if repSum == nil || repSum.Attempts != 9 || len(repSum.Samples) != 3 || repSum.HasOmitted {
			t.Fatalf("repeated 3 paths = %+v, want attempts=9 samples=3 HasOmitted=false", repSum)
		}

		recNine := NewOutsidePathRecorder(gate)
		for i := range 9 {
			recNine.Record(fmt.Sprintf("/%c", 'a'+i))
		}
		nineSum := recNine.Summary()
		if nineSum == nil || nineSum.Attempts != 9 || len(nineSum.Samples) != MaxOutsidePathSamples || !nineSum.HasOmitted {
			t.Fatalf("nine distinct paths = %+v, want attempts=9 samples=8 HasOmitted=true", nineSum)
		}
	})
}

func loadRealRuntimesForOutsideTests(t *testing.T) []struct {
	name string
	rt   Runtime
} {
	t.Helper()
	imageDir := strings.TrimSpace(os.Getenv("PW_PORTABLE_PYTHON_IMAGE_DIR"))
	if imageDir == "" {
		t.Skip("PW_PORTABLE_PYTHON_IMAGE_DIR not set; skipping real-engine outside-path tests")
	}
	manifest, err := LoadImageManifest(filepath.Join(imageDir, "image-manifest.json"))
	testutil.FailErr(t, "load image manifest", err)
	testutil.FailErr(t, "verify image", VerifyImage(imageDir, manifest))
	wasmPath, _, _, err := ResolveImagePaths(imageDir, manifest)
	testutil.FailErr(t, "resolve image paths", err)
	wasmBytes, err := os.ReadFile(wasmPath)
	testutil.FailErr(t, "read wasm", err)

	var out []struct {
		name string
		rt   Runtime
	}

	wRT, err := NewWazeroRuntime(context.Background(), RuntimeConfig{
		Backend:             BackendWazeroCompiler,
		WasmBytes:           wasmBytes,
		ImageDir:            imageDir,
		Manifest:            manifest,
		EnforceImportAudit:  true,
		UseTrustedBootstrap: true,
		ScratchRoot:         t.TempDir(),
		Clock:               NewSystemClock(),
		Entropy:             CryptoEntropy{},
	})
	testutil.FailErr(t, "create wazero runtime", err)
	t.Cleanup(func() { _ = wRT.Close(context.Background()) })
	out = append(out, struct {
		name string
		rt   Runtime
	}{name: "wazero", rt: wRT})

	if engineDir := strings.TrimSpace(os.Getenv("PW_PORTABLE_PYTHON_ENGINE_DIR")); engineDir != "" {
		nRT, err := NewVerifiedRuntime(context.Background(), RuntimeConfig{
			Backend:             BackendNativeAOT,
			EngineDir:           engineDir,
			WasmBytes:           wasmBytes,
			ImageDir:            imageDir,
			Manifest:            manifest,
			EnforceImportAudit:  true,
			UseTrustedBootstrap: true,
			ScratchRoot:         t.TempDir(),
			Clock:               NewSystemClock(),
			Entropy:             CryptoEntropy{},
		})
		testutil.FailErr(t, "create native AOT runtime", err)
		t.Cleanup(func() { _ = nRT.Close(context.Background()) })
		out = append(out, struct {
			name string
			rt   Runtime
		}{name: "native", rt: nRT})
	}
	return out
}

type denyPathObserver struct {
	denyRel  string
	stopRel  string
	admitted int
}

func (o *denyPathObserver) Admit(_ context.Context, op ReachedOperation) (OperationDecision, error) {
	o.admitted++
	if o.stopRel != "" && op.Target.RelPath == o.stopRel {
		return OperationDecision{
			Kind:   DecisionStop,
			Reason: "stopped by test policy",
			Stop: &TerminalStop{
				Code:   StopEffectNotAllowed,
				Reason: "stopped by test policy",
			},
		}, nil
	}
	if o.denyRel != "" && op.Target.RelPath == o.denyRel {
		return OperationDecision{Kind: DecisionDeny, Errno: ErrnoEACCES, Reason: "in-root denial"}, nil
	}
	return OperationDecision{Kind: DecisionAllow}, nil
}

func (o *denyPathObserver) RecordOutcome(_ context.Context, _ string, _ OperationOutcome) {}

func TestRealEnginesOutsidePathObservations(t *testing.T) {
	runtimes := loadRealRuntimesForOutsideTests(t)
	ctx := context.Background()

	for _, entry := range runtimes {
		t.Run(entry.name, func(t *testing.T) {
			t.Run("clean_run_zero_observations", func(t *testing.T) {
				var stdout bytes.Buffer
				adapter := newMemWorkspaceAdapter(map[string][]byte{"hello.txt": []byte("world")})
				res, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "clean-" + entry.name,
					Mode:        ModeCode,
					Code:        `print(open("/workspace/hello.txt").read())`,
					CWD:         "/workspace",
					Stdout:      &stdout,
					Mounts:      []MountSpec{{GuestPath: "/workspace", Namespace: NamespaceWorkspace, RootID: "r1", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute clean run", err)
				if res.ExitCode != 0 || !res.CleanCompletion {
					t.Fatalf("clean run failed: exit=%d clean=%v stderr=%q", res.ExitCode, res.CleanCompletion, res.GuestStderr)
				}
				if strings.TrimSpace(stdout.String()) != "world" {
					t.Fatalf("stdout = %q, want world", stdout.String())
				}
				if !res.OutsidePaths.Empty() {
					t.Fatalf("clean run recorded outside paths: %+v", res.OutsidePaths)
				}
			})

			t.Run("three_distinct_caught_first_seen_order_and_repeats", func(t *testing.T) {
				var stdout bytes.Buffer
				adapter := newMemWorkspaceAdapter(map[string][]byte{"ok.txt": []byte("ok")})
				code := `
import os
for p in ("/etc/passwd", "/var/log/app.log", "/opt/secret.txt", "/etc/passwd"):
    try:
        open(p).read()
    except OSError:
        pass
try:
    os.listdir("/")
except OSError:
    pass
print("done")
`
				res, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "caught-" + entry.name,
					Mode:        ModeCode,
					Code:        code,
					CWD:         "/workspace",
					Stdout:      &stdout,
					Mounts:      []MountSpec{{GuestPath: "/workspace", Namespace: NamespaceWorkspace, RootID: "r1", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute caught outside paths", err)
				if res.ExitCode != 0 || !res.CleanCompletion || strings.TrimSpace(stdout.String()) != "done" {
					t.Fatalf("unexpected run outcome: exit=%d clean=%v stdout=%q stderr=%q", res.ExitCode, res.CleanCompletion, stdout.String(), res.GuestStderr)
				}
				if res.OutsidePaths.Empty() {
					t.Fatal("expected outside path observations")
				}
				if res.OutsidePaths.Attempts < 5 {
					t.Fatalf("attempts = %d, want >= 5", res.OutsidePaths.Attempts)
				}
				want := []string{"/etc/passwd", "/var/log/app.log", "/opt/secret.txt", "/"}
				if len(res.OutsidePaths.Samples) != len(want) {
					t.Fatalf("samples = %+v, want %v", res.OutsidePaths.Samples, want)
				}
				for i, w := range want {
					if res.OutsidePaths.Samples[i].Path != w {
						t.Fatalf("sample[%d] = %q, want %q", i, res.OutsidePaths.Samples[i].Path, w)
					}
				}
			})

			t.Run("more_than_eight_distinct_paths_and_repeats_after_cap", func(t *testing.T) {
				adapter := newMemWorkspaceAdapter(nil)
				code := `
for i in range(12):
    try:
        open(f"/outside/file_{i}.txt")
    except OSError:
        pass
for _ in range(3):
    try:
        open("/outside/file_0.txt")
    except OSError:
        pass
`
				res, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "cap-" + entry.name,
					Mode:        ModeCode,
					Code:        code,
					CWD:         "/workspace",
					Mounts:      []MountSpec{{GuestPath: "/workspace", Namespace: NamespaceWorkspace, RootID: "r1", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute >8 outside paths", err)
				if res.OutsidePaths.Empty() {
					t.Fatal("expected outside path observations")
				}
				if len(res.OutsidePaths.Samples) != MaxOutsidePathSamples {
					t.Fatalf("samples len = %d, want %d", len(res.OutsidePaths.Samples), MaxOutsidePathSamples)
				}
				for i := range MaxOutsidePathSamples {
					want := fmt.Sprintf("/outside/file_%d.txt", i)
					if res.OutsidePaths.Samples[i].Path != want {
						t.Fatalf("sample[%d] = %q, want %q", i, res.OutsidePaths.Samples[i].Path, want)
					}
				}
				if res.OutsidePaths.Attempts < 15 {
					t.Fatalf("attempts = %d, want >= 15", res.OutsidePaths.Attempts)
				}
			})

			t.Run("slash_attachment_yields_zero_catch_all_events", func(t *testing.T) {
				adapter := newMemWorkspaceAdapter(map[string][]byte{"etc/hosts": []byte("127.0.0.1 localhost")})
				var stdout bytes.Buffer
				res, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "slash-" + entry.name,
					Mode:        ModeCode,
					Code:        `print(open("/etc/hosts").read())`,
					CWD:         "/",
					Stdout:      &stdout,
					Mounts:      []MountSpec{{GuestPath: "/", Namespace: NamespaceWorkspace, RootID: "r-slash", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute slash attachment", err)
				if res.ExitCode != 0 || strings.TrimSpace(stdout.String()) != "127.0.0.1 localhost" {
					t.Fatalf("slash run failed: exit=%d stdout=%q stderr=%q", res.ExitCode, stdout.String(), res.GuestStderr)
				}
				if !res.OutsidePaths.Empty() {
					t.Fatalf("slash attachment must yield zero outside-path observations, got %+v", res.OutsidePaths)
				}
			})

			t.Run("in_root_refusal_produces_zero_outside_observations", func(t *testing.T) {
				adapter := newMemWorkspaceAdapter(map[string][]byte{"blocked.txt": []byte("nope")})
				obs := &denyPathObserver{denyRel: "blocked.txt"}
				res, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "inroot-" + entry.name,
					Mode:        ModeCode,
					Code: `
try:
    open("/workspace/blocked.txt").read()
except OSError:
    pass
`,
					CWD:      "/workspace",
					Observer: obs,
					Mounts:   []MountSpec{{GuestPath: "/workspace", Namespace: NamespaceWorkspace, RootID: "r1", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute in-root refusal", err)
				if res.ExitCode != 0 {
					t.Fatalf("unexpected exit=%d stderr=%q", res.ExitCode, res.GuestStderr)
				}
				if !res.OutsidePaths.Empty() {
					t.Fatalf("in-root policy refusal must not record outside paths, got %+v", res.OutsidePaths)
				}
			})

			t.Run("terminal_stop_retains_prior_outside_observation", func(t *testing.T) {
				adapter := newMemWorkspaceAdapter(map[string][]byte{"stop.txt": []byte("halt")})
				obs := &denyPathObserver{stopRel: "stop.txt"}
				res, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "stop-" + entry.name,
					Mode:        ModeCode,
					Code: `
try:
    open("/outside/before_stop.txt")
except OSError:
    pass
open("/workspace/stop.txt").read()
`,
					CWD:      "/workspace",
					Observer: obs,
					Mounts:   []MountSpec{{GuestPath: "/workspace", Namespace: NamespaceWorkspace, RootID: "r1", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute terminal stop", err)
				if res.Stop == nil {
					t.Fatalf("expected terminal stop, got nil (exit=%d)", res.ExitCode)
				}
				if res.OutsidePaths.Empty() || len(res.OutsidePaths.Samples) != 1 || res.OutsidePaths.Samples[0].Path != "/outside/before_stop.txt" {
					t.Fatalf("expected prior outside observation to survive terminal stop, got %+v", res.OutsidePaths)
				}
			})

			t.Run("stdin_mode_records_outside_path", func(t *testing.T) {
				adapter := newMemWorkspaceAdapter(nil)
				res, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "stdin-" + entry.name,
					Mode:        ModeStdin,
					Stdin:       strings.NewReader("try:\n    open('/outside/from_stdin.txt')\nexcept OSError:\n    pass\n"),
					CWD:         "/workspace",
					Mounts:      []MountSpec{{GuestPath: "/workspace", Namespace: NamespaceWorkspace, RootID: "r1", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute stdin mode", err)
				if res.OutsidePaths.Empty() || res.OutsidePaths.Samples[0].Path != "/outside/from_stdin.txt" {
					t.Fatalf("stdin outside paths = %+v, want /outside/from_stdin.txt", res.OutsidePaths)
				}
			})

			t.Run("mount_ancestor_stat_suppressed_while_open_and_sibling_recorded", func(t *testing.T) {
				adapter := newMemWorkspaceAdapter(map[string][]byte{"hello.txt": []byte("hi")})
				// 1. Path.resolve() on admitted file + explicit stat of strict ancestor -> refused with 0 advisory.
				resQuiet, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "anc-quiet-" + entry.name,
					Mode:        ModeCode,
					Code: `
import os
from pathlib import Path
p = Path("/work/team/app/hello.txt").resolve()
assert str(p) == "/work/team/app/hello.txt", str(p)
for anc in ("/work", "/work/team"):
    try:
        os.stat(anc)
        raise AssertionError("ancestor stat unexpectedly succeeded: " + anc)
    except FileNotFoundError:
        pass
`,
					CWD:    "/work/team/app",
					Mounts: []MountSpec{{GuestPath: "/work/team/app", Namespace: NamespaceWorkspace, RootID: "r1", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute ancestor quiet check", err)
				if resQuiet.ExitCode != 0 {
					t.Fatalf("ancestor quiet exit=%d stderr=%q", resQuiet.ExitCode, resQuiet.GuestStderr)
				}
				if !resQuiet.OutsidePaths.Empty() {
					t.Fatalf("Path.resolve + ancestor stat must record zero outside paths, got %+v", resQuiet.OutsidePaths)
				}

				// 2. Open/listdir on ancestor -> PermissionError; stat/lstat on non-ancestors -> FileNotFoundError; all recorded.
				resRec, err := entry.rt.Execute(ctx, Invocation{
					ExecutionID: "anc-rec-" + entry.name,
					Mode:        ModeCode,
					Code: `
import os
for fn, want_exc in (
    (lambda: os.listdir("/work/team"), PermissionError),
    (lambda: open("/etc/hosts"), PermissionError),
    (lambda: os.stat("/work/team/sibling"), FileNotFoundError),
    (lambda: os.lstat("/work2"), FileNotFoundError),
):
    try:
        fn()
    except want_exc:
        pass
    else:
        raise AssertionError("expected exception")
`,
					CWD:    "/work/team/app",
					Mounts: []MountSpec{{GuestPath: "/work/team/app", Namespace: NamespaceWorkspace, RootID: "r1", Adapter: adapter}},
				})
				testutil.FailErr(t, "execute ancestor open and sibling stat", err)
				if resRec.ExitCode != 0 {
					t.Fatalf("ancestor record exit=%d stderr=%q", resRec.ExitCode, resRec.GuestStderr)
				}
				if resRec.OutsidePaths.Empty() || len(resRec.OutsidePaths.Samples) != 4 {
					t.Fatalf("expected 4 recorded samples for ancestor open + open + stat + lstat, got %+v", resRec.OutsidePaths)
				}
				want := []string{"/work/team", "/etc/hosts", "/work/team/sibling", "/work2"}
				for i, w := range want {
					if resRec.OutsidePaths.Samples[i].Path != w {
						t.Fatalf("sample[%d] = %q, want %q (all=%+v)", i, resRec.OutsidePaths.Samples[i].Path, w, resRec.OutsidePaths.Samples)
					}
				}
			})
		})
	}
}

func TestRefusingRootFSMountAncestorStatException(t *testing.T) {
	t.Parallel()
	gate := NewViewGate()
	gate.Activate()
	rec := NewOutsidePathRecorder(gate)
	root := newRefusingRootFS(rec, "/work/team/app", "/usr/local/lib")

	// Strict non-root ancestors: Stat/Lstat return ENOENT and record nothing.
	for _, anc := range []string{"work", "work/team", "usr", "usr/local"} {
		if _, errno := root.Stat(anc); errno != experimentalsys.ENOENT {
			t.Fatalf("Stat(%q) errno = %v, want ENOENT", anc, errno)
		}
		if _, errno := root.Lstat(anc); errno != experimentalsys.ENOENT {
			t.Fatalf("Lstat(%q) errno = %v, want ENOENT", anc, errno)
		}
	}
	if !rec.Summary().Empty() {
		t.Fatalf("strict ancestor Stat/Lstat must not record, got %+v", rec.Summary())
	}

	// Never suppress: root "/", traversal "..", prefix lookalike, descendant (ENOENT on Stat),
	// or OpenFile/Readlink/Mkdir (EACCES).
	if _, errno := root.Stat("/"); errno != experimentalsys.ENOENT {
		t.Fatalf("Stat(/) errno = %v, want ENOENT", errno)
	}
	if _, errno := root.Stat("work/team/../team"); errno != experimentalsys.ENOENT {
		t.Fatalf("Stat(traversal) errno = %v, want ENOENT", errno)
	}
	if _, errno := root.Stat("work2"); errno != experimentalsys.ENOENT {
		t.Fatalf("Stat(lookalike) errno = %v, want ENOENT", errno)
	}
	if _, errno := root.Stat("work/team/other"); errno != experimentalsys.ENOENT {
		t.Fatalf("Stat(descendant) errno = %v, want ENOENT", errno)
	}
	if _, errno := root.OpenFile("work/team", experimentalsys.O_RDONLY, 0); errno != experimentalsys.EACCES {
		t.Fatalf("OpenFile(ancestor) errno = %v, want EACCES", errno)
	}
	if _, errno := root.Readlink("work/team"); errno != experimentalsys.EACCES {
		t.Fatalf("Readlink(ancestor) errno = %v, want EACCES", errno)
	}
	if errno := root.Mkdir("work/team", 0o755); errno != experimentalsys.EACCES {
		t.Fatalf("Mkdir(ancestor) errno = %v, want EACCES", errno)
	}

	got := rec.Summary()
	if got == nil || got.Attempts != 7 {
		t.Fatalf("expected 7 recorded denials for non-exempt ops, got %+v", got)
	}
}
