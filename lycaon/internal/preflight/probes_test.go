package preflight

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/ocrengine"
	"github.com/lycaon/lycaon/internal/platformfloor"
	"github.com/lycaon/lycaon/internal/policycode"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/userpath"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
)

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	os.Exit(m.Run())
}

func run(t *testing.T, p Probe, env Env) Result {
	t.Helper()
	res := p.Run(context.Background(), env)
	res.ID = p.ID()
	return res
}

func TestCommandPathProbe(t *testing.T) {
	if got := run(t, commandPathProbe{}, Env{UserPathSource: userpath.SourceConfigured}); got.Status != StatusOK {
		t.Fatalf("configured path status = %q, want ok", got.Status)
	}
	if got := run(t, commandPathProbe{}, Env{UserPathSource: userpath.SourceProbe}); got.Status != StatusOK {
		t.Fatalf("login-shell path status = %q, want ok", got.Status)
	}
	got := run(t, commandPathProbe{}, Env{
		UserPathSource:  userpath.SourceInherited,
		UserPathFailure: userpath.FailureShellUnavailable,
	})
	if got.Status != StatusDegraded || got.Code != CodeCommandPathLimited {
		t.Fatalf("got %q/%q, want degraded/%s", got.Status, got.Code, CodeCommandPathLimited)
	}
	if got.Detail["source"] != "inherited" || got.Detail["reason"] != "shell_unavailable" {
		t.Fatalf("detail = %v", got.Detail)
	}
}

func TestRecoveryProbeNamesWhatWasLeft(t *testing.T) {
	items := make([]UnsettledItem, 7)
	for i := range items {
		items[i] = UnsettledItem{ID: "id" + strconv.Itoa(i), Name: "chat" + strconv.Itoa(i/2)}
	}
	for name, tc := range map[string]struct {
		left            Unsettled
		ids, more, seen string
	}{
		"nothing left":     {},
		"one name for two": {left: Unsettled{Items: items[:2]}, ids: "id0, id1", seen: "chat0"},
		"exactly listed":   {left: Unsettled{Items: items[:5]}, ids: "id0, id1, id2, id3, id4", seen: "chat0, chat1, chat2"},
		"more than listed": {left: Unsettled{Items: items}, ids: "id0, id1, id2, id3, id4", more: "2", seen: "chat0, chat1, chat2, chat3"},
		"a whole recovery": {left: Unsettled{Recoveries: []string{"session turns"}}},
	} {
		t.Run(name, func(t *testing.T) {
			got := run(t, recoveryProbe{}, Env{UnsettledRecovery: func(context.Context) Unsettled { return tc.left }})
			if settled := len(tc.left.Items)+len(tc.left.Recoveries) == 0; (got.Status == StatusOK) != settled {
				t.Fatalf("status = %s", got.Status)
			}
			if got.Detail["items"] != tc.ids || got.Detail["more_items"] != tc.more || got.Names["items"] != tc.seen || got.Names["more_items"] != "" {
				t.Errorf("result = %+v, want ids %q and %q more, names %q", got, tc.ids, tc.more, tc.seen)
			}
			if len(tc.left.Recoveries) > 0 && got.Detail["recoveries"] != tc.left.Recoveries[0] {
				t.Errorf("recoveries = %q", got.Detail["recoveries"])
			}
		})
	}
}

func TestOSVersionProbe(t *testing.T) {
	cases := []struct {
		name     string
		version  string
		err      error
		want     Status
		wantCode string
	}{
		{name: "at the floor", version: platformfloor.HostOSMin(), want: StatusOK},
		{name: "far above the floor", version: "9999.1", want: StatusOK},
		{name: "below the floor", version: "1.9", want: StatusBlocked, wantCode: CodeOSBelowFloor},
		{name: "version unreadable", err: errors.New("uname failed"), want: StatusDegraded, wantCode: CodeOSBelowFloor},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := run(t, osVersionProbe{}, Env{
				OSProductVer: func() (string, error) { return tc.version, tc.err },
			})
			if got.Status != tc.want {
				t.Fatalf("status = %q, want %q (version %q)", got.Status, tc.want, tc.version)
			}
			if got.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", got.Code, tc.wantCode)
			}
			if tc.want != StatusOK && got.Detail["component"] != osComponent {
				t.Fatalf("detail = %v, want component %s", got.Detail, osComponent)
			}
		})
	}
}

func TestOSVersionProbeComparesGlibcAfterTheOS(t *testing.T) {
	osOK := func() (string, error) { return platformfloor.HostOSMin(), nil }
	t.Run("at the glibc floor", func(t *testing.T) {
		got := run(t, osVersionProbe{}, Env{
			OSProductVer: osOK,
			LibcVersion:  func() (string, error) { return platformfloor.LinuxGlibcMin(), nil },
		})
		if got.Status != StatusOK {
			t.Fatalf("status = %q, want ok (%v)", got.Status, got.Detail)
		}
	})
	t.Run("below the glibc floor", func(t *testing.T) {
		got := run(t, osVersionProbe{}, Env{
			OSProductVer: osOK,
			LibcVersion:  func() (string, error) { return "2.17", nil },
		})
		if got.Status != StatusBlocked || got.Code != CodeOSBelowFloor {
			t.Fatalf("got %q/%q, want blocked/%s", got.Status, got.Code, CodeOSBelowFloor)
		}
		want := map[string]string{"reason": ReasonOSBelowFloor, "component": "glibc", "want": platformfloor.LinuxGlibcMin(), "got": "2.17"}
		if !maps.Equal(got.Detail, want) {
			t.Fatalf("detail = %v, want %v", got.Detail, want)
		}
	})
	t.Run("glibc unreadable", func(t *testing.T) {
		got := run(t, osVersionProbe{}, Env{
			OSProductVer: osOK,
			LibcVersion:  func() (string, error) { return "", errors.New("no libc") },
		})
		if got.Status != StatusDegraded || got.Code != CodeOSBelowFloor {
			t.Fatalf("got %q/%q, want degraded/%s", got.Status, got.Code, CodeOSBelowFloor)
		}
		want := map[string]string{"reason": ReasonOSUnreadable, "component": "glibc"}
		if !maps.Equal(got.Detail, want) {
			t.Fatalf("detail = %v, want %v", got.Detail, want)
		}
	})
	t.Run("os verdict wins over glibc", func(t *testing.T) {
		got := run(t, osVersionProbe{}, Env{
			OSProductVer: func() (string, error) { return "1.0", nil },
			LibcVersion:  func() (string, error) { return "2.17", nil },
		})
		if got.Status != StatusBlocked || got.Detail["component"] != osComponent {
			t.Fatalf("got %q with detail %v, want the os verdict first", got.Status, got.Detail)
		}
	})
	t.Run("no os reader still compares glibc", func(t *testing.T) {
		got := run(t, osVersionProbe{}, Env{LibcVersion: func() (string, error) { return "2.17", nil }})
		if got.Status != StatusBlocked || got.Detail["component"] != "glibc" {
			t.Fatalf("got %q with detail %v, want a glibc verdict", got.Status, got.Detail)
		}
	})
}

func TestKernelReleaseKeepsLeadingNumericFields(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"6.2.0-39-generic", "6.2.0"},
		{"7.2.7-arch1-1", "7.2.7"},
		{"6.17.9-76061709-generic", "6.17.9"},
		{" 5.15.0 ", "5.15.0"},
		{"6.1", "6.1"},
	}
	for _, c := range cases {
		got, err := kernelRelease(c.raw)
		testutil.FailErr(t, "normalise "+c.raw, err)
		if got != c.want {
			t.Fatalf("kernelRelease(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
	for _, raw := range []string{"garbage", "", "-generic", "."} {
		if got, err := kernelRelease(raw); err == nil {
			t.Fatalf("kernelRelease(%q) = %q, want an error", raw, got)
		}
	}
}

func TestGlibcVersionFromELFRejectsNonELFAndMissingFiles(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "libc.so.6")
	testutil.FailErr(t, "write non-ELF fixture", os.WriteFile(plain, []byte("not an elf"), 0o644))
	if got, err := glibcVersionFromELF(plain); err == nil {
		t.Fatalf("glibcVersionFromELF(non-ELF) = %q, want an error", got)
	}
	if got, err := glibcVersionFromELF(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatalf("glibcVersionFromELF(missing) = %q, want an error", got)
	}
}

func TestConfigDirProbe(t *testing.T) {
	t.Run("writable", func(t *testing.T) {
		got := run(t, configDirProbe{}, Env{ConfigDir: filepath.Join(t.TempDir(), "lycaon")})
		if got.Status != StatusOK {
			t.Fatalf("status = %q, want ok (%v)", got.Status, got.Detail)
		}
	})

	t.Run("unresolved", func(t *testing.T) {
		got := run(t, configDirProbe{}, Env{ConfigDir: ""})
		if got.Status != StatusBlocked || got.Code != CodeConfigDirUnwritable {
			t.Fatalf("got %q/%q, want blocked/%s", got.Status, got.Code, CodeConfigDirUnwritable)
		}
	})

	t.Run("read only", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root defeats the mode bits this case relies on")
		}
		parent := t.TempDir()
		if err := os.Chmod(parent, 0o500); err != nil {
			testutil.FailErr(t, "chmod parent read-only", err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		got := run(t, configDirProbe{}, Env{ConfigDir: filepath.Join(parent, "lycaon")})
		if got.Status != StatusBlocked || got.Code != CodeConfigDirUnwritable {
			t.Fatalf("got %q/%q, want blocked/%s", got.Status, got.Code, CodeConfigDirUnwritable)
		}
	})
}

// File-opening probes share the descriptor-exhaustion condition.
func TestHostFileLimitClassification(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantCode   string
		wantReason string
	}{
		{
			name:       "process limit",
			err:        &fs.PathError{Op: "open", Path: "config", Err: syscall.EMFILE},
			wantCode:   CodeHostFileLimitReached,
			wantReason: ReasonFileLimitProcess,
		},
		{
			name:       "system limit",
			err:        fmt.Errorf("load manifest: %w", &fs.PathError{Op: "open", Path: "m", Err: syscall.ENFILE}),
			wantCode:   CodeHostFileLimitReached,
			wantReason: ReasonFileLimitSystem,
		},
		// A real permissions failure must keep reaching its own condition.
		{name: "permission denied", err: &fs.PathError{Op: "open", Path: "config", Err: syscall.EACCES}},
		{name: "plain error", err: errors.New("no such manifest")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := hostFileLimitResult(tc.err)
			if tc.wantCode == "" {
				if ok {
					t.Fatalf("classified %v as %q; only EMFILE/ENFILE are the file limit", tc.err, got.Code)
				}
				return
			}
			if !ok {
				t.Fatalf("did not classify %v as the file limit", tc.err)
			}
			if got.Code != tc.wantCode || got.Status != StatusBlocked {
				t.Fatalf("got %q/%q, want blocked/%s", got.Status, got.Code, tc.wantCode)
			}
			if got.Detail["reason"] != tc.wantReason {
				t.Fatalf("reason = %q, want %q", got.Detail["reason"], tc.wantReason)
			}
		})
	}
}

// The scanner resolver classifies every failure as a missing engine, whose copy
// tells the user to reinstall the app. Out of descriptors, nothing is missing.
func TestScannerEngineProbeReportsFileLimitNotMissingEngine(t *testing.T) {
	got := run(t, scannerEngineProbe{}, Env{
		ResolveScanner: func() (string, string, error) {
			return "", "not_found", &fs.PathError{Op: "open", Path: "manifest.yaml", Err: syscall.EMFILE}
		},
	})
	if got.Code != CodeHostFileLimitReached {
		t.Fatalf("code = %q, want %s — a descriptor limit is not a missing engine", got.Code, CodeHostFileLimitReached)
	}
}

func TestDiskSpaceProbe(t *testing.T) {
	cases := []struct {
		name string
		free uint64
		err  error
		want Status
	}{
		{name: "plenty", free: 50 << 30, want: StatusOK},
		{name: "low", free: 1 << 30, want: StatusDegraded},
		{name: "exactly at the floor", free: diskSpaceFloorBytes, want: StatusOK},
		// An unreadable statfs is not evidence the disk is full.
		{name: "statfs error", err: errors.New("statfs failed"), want: StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := run(t, diskSpaceProbe{}, Env{
				ConfigDir: t.TempDir(),
				FreeBytes: func(string) (uint64, error) { return tc.free, tc.err },
			})
			if got.Status != tc.want {
				t.Fatalf("status = %q, want %q", got.Status, tc.want)
			}
		})
	}
}

func TestScannerEngineProbe(t *testing.T) {
	cases := []struct {
		name       string
		reason     string
		err        error
		want       Status
		wantReason string
	}{
		{name: "resolves", want: StatusOK},
		{name: "not found", reason: "not_found", err: errors.New("missing"), want: StatusDegraded, wantReason: "not_found"},
		{name: "checksum mismatch", reason: "checksum", err: errors.New("bad checksum"), want: StatusDegraded, wantReason: "checksum"},
		{name: "unclassified error", err: errors.New("boom"), want: StatusDegraded, wantReason: "not_found"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := run(t, scannerEngineProbe{}, Env{
				ResolveScanner: func() (string, string, error) { return "", tc.reason, tc.err },
			})
			if got.Status != tc.want {
				t.Fatalf("status = %q, want %q", got.Status, tc.want)
			}
			if tc.wantReason != "" && got.Detail["reason"] != tc.wantReason {
				t.Fatalf("reason = %q, want %q", got.Detail["reason"], tc.wantReason)
			}
		})
	}
}

var errBrowserProbe = errors.New("browser check failed")

func TestBrowserEngineProbe(t *testing.T) {
	t.Run("no checker wired", func(t *testing.T) {
		if got := run(t, browserEngineProbe{}, Env{}); got.Status != StatusOK {
			t.Fatalf("status = %q, want ok", got.Status)
		}
	})

	t.Run("usable", func(t *testing.T) {
		got := run(t, browserEngineProbe{}, Env{
			CheckBrowser: func(context.Context) (BrowserReason, error) { return "", nil },
		})
		if got.Status != StatusOK {
			t.Fatalf("status = %q, want ok", got.Status)
		}
	})

	t.Run("unusable", func(t *testing.T) {
		got := run(t, browserEngineProbe{}, Env{
			CheckBrowser: func(context.Context) (BrowserReason, error) { return ReasonBrowserUnusable, errBrowserProbe },
		})
		if got.Status != StatusDegraded || got.Code != policycode.BrowserEngineUnavailable.String() || got.Detail["reason"] != string(ReasonBrowserUnusable) {
			t.Fatalf("got %q/%q/%v, want degraded/%s/%s", got.Status, got.Code, got.Detail, policycode.BrowserEngineUnavailable, ReasonBrowserUnusable)
		}
	})

	for _, reason := range []BrowserReason{ReasonBrowserManagedCacheMissing, ReasonBrowserBundleMissing} {
		t.Run(string(reason), func(t *testing.T) {
			got := run(t, browserEngineProbe{}, Env{
				CheckBrowser: func(context.Context) (BrowserReason, error) { return reason, errBrowserProbe },
			})
			if got.Status != StatusDegraded || got.Code != policycode.BrowserEngineUnavailable.String() || got.Detail["reason"] != string(reason) {
				t.Fatalf("got %q/%q/%v, want degraded/%s/%s", got.Status, got.Code, got.Detail, policycode.BrowserEngineUnavailable, reason)
			}
		})
	}

	t.Run("failure without reason defaults", func(t *testing.T) {
		got := run(t, browserEngineProbe{}, Env{
			CheckBrowser: func(context.Context) (BrowserReason, error) { return "", errBrowserProbe },
		})
		if got.Status != StatusDegraded || got.Detail["reason"] != string(ReasonBrowserUnusable) {
			t.Fatalf("got %q/%v, want degraded/%s", got.Status, got.Detail, ReasonBrowserUnusable)
		}
	})
}

func TestProviderConfiguredProbe(t *testing.T) {
	noneMissing := func() map[string]string { return nil }

	degraded := Env{ProviderCount: func() int { return 0 }, MissingRoleProviders: noneMissing}
	if got := run(t, providerConfiguredProbe{}, degraded); got.Status != StatusDegraded || got.Code != CodeNoProviderConfigured {
		t.Fatalf("got %q/%q, want degraded/%s", got.Status, got.Code, CodeNoProviderConfigured)
	}

	healthy := Env{ProviderCount: func() int { return 1 }, MissingRoleProviders: noneMissing}
	if got := run(t, providerConfiguredProbe{}, healthy); got.Status != StatusOK {
		t.Fatalf("status = %q, want ok", got.Status)
	}
}

// An assigned provider can be missing even when other providers are configured.
func TestProviderConfiguredProbeChecksAssignedRoles(t *testing.T) {
	env := Env{
		ProviderCount:        func() int { return 1 },
		MissingRoleProviders: func() map[string]string { return map[string]string{"coordinator": "fireworks-1"} },
	}
	got := run(t, providerConfiguredProbe{}, env)
	if got.Status != StatusDegraded || got.Code != CodeNoProviderConfigured {
		t.Fatalf("got %q/%q, want degraded/%s", got.Status, got.Code, CodeNoProviderConfigured)
	}
	if got.Detail["coordinator"] != "fireworks-1" {
		t.Fatalf("detail = %v, want the unconfigured role named", got.Detail)
	}
}

// TestProviderConfiguredProbeUnwiredDegrades pins the fail-closed direction: a
// probe missing its callbacks has established nothing and must not report ok.
func TestProviderConfiguredProbeUnwiredDegrades(t *testing.T) {
	for name, env := range map[string]Env{
		"no callbacks":    {},
		"count only":      {ProviderCount: func() int { return 1 }},
		"role check only": {MissingRoleProviders: func() map[string]string { return nil }},
	} {
		if got := run(t, providerConfiguredProbe{}, env); got.Status != StatusDegraded {
			t.Fatalf("%s: status = %q, want degraded", name, got.Status)
		}
	}
}

func TestRegistryOverallIsWorstStatus(t *testing.T) {
	reg := Default()

	// Everything healthy except a missing provider (degraded).
	env := Env{
		ConfigDir:            filepath.Join(t.TempDir(), "lycaon"),
		FreeBytes:            func(string) (uint64, error) { return 50 << 30, nil },
		OSProductVer:         func() (string, error) { return platformfloor.HostOSMin(), nil },
		ProviderCount:        func() int { return 0 },
		MissingRoleProviders: func() map[string]string { return nil },
		ResolveScanner:       func() (string, string, error) { return "/opt/opengrep", "", nil },
	}

	results, overall := reg.Run(context.Background(), env)
	if len(results) != len(reg.probes) {
		t.Fatalf("got %d results for %d probes", len(results), len(reg.probes))
	}
	if overall != StatusDegraded {
		t.Fatalf("overall = %q, want degraded", overall)
	}

	// A blocked probe must dominate a degraded one.
	env.OSProductVer = func() (string, error) { return "1.0", nil }
	if _, overall = reg.Run(context.Background(), env); overall != StatusBlocked {
		t.Fatalf("overall = %q, want blocked", overall)
	}
}

func TestRegistryPreservesWireOrder(t *testing.T) {
	reg := NewRegistry(providerConfiguredProbe{}, osVersionProbe{}, liteSlotProbe{})
	results, _ := reg.Run(t.Context(), Env{})
	want := []string{"provider_configured", "os_version", "lite_slot"}
	if len(results) != len(want) {
		t.Fatalf("got %d results, want %d", len(results), len(want))
	}
	for i, id := range want {
		if results[i].ID != id {
			t.Fatalf("probe %d = %q, want %q", i, results[i].ID, id)
		}
	}
}

func TestOKResultsCarryNoCode(t *testing.T) {
	results, _ := Default().Run(context.Background(), Env{
		ConfigDir:            filepath.Join(t.TempDir(), "lycaon"),
		FreeBytes:            func(string) (uint64, error) { return 50 << 30, nil },
		OSProductVer:         func() (string, error) { return platformfloor.HostOSMin(), nil },
		ProviderCount:        func() int { return 2 },
		MissingRoleProviders: func() map[string]string { return nil },
		ResolveScanner:       func() (string, string, error) { return "/opt/opengrep", "", nil },
	})

	for _, r := range results {
		if r.Status == StatusOK && r.Code != "" {
			t.Fatalf("probe %s is ok but carries code %q", r.ID, r.Code)
		}
	}
}

func TestLiteSlotProbe(t *testing.T) {
	if got := run(t, liteSlotProbe{}, Env{}); got.Status != StatusOK {
		t.Fatalf("unwired status = %q want ok", got.Status)
	}
	if got := run(t, liteSlotProbe{}, Env{LiteSlotUnavailable: func() (bool, map[string]string) { return false, nil }}); got.Status != StatusOK {
		t.Fatalf("ready status = %q want ok", got.Status)
	}
	got := run(t, liteSlotProbe{}, Env{
		LiteSlotUnavailable: func() (bool, map[string]string) {
			return true, map[string]string{"reason": "silent", "provider_id": "ollama-1"}
		},
	})
	if got.Status != StatusDegraded || got.Code != CodeLiteUnavailable {
		t.Fatalf("got %q/%q want degraded/%s", got.Status, got.Code, CodeLiteUnavailable)
	}
	if got.Detail["reason"] != "silent" || got.Detail["provider_id"] != "ollama-1" {
		t.Fatalf("detail = %v", got.Detail)
	}
}

func TestDecisionEngineProbe(t *testing.T) {
	t.Run("no checker wired", func(t *testing.T) {
		if got := run(t, decisionEngineProbe{}, Env{}); got.Status != StatusOK {
			t.Fatalf("status = %q, want ok", got.Status)
		}
	})

	t.Run("answering", func(t *testing.T) {
		got := run(t, decisionEngineProbe{}, Env{
			CheckDecisionEngine: func(context.Context) DecisionReason { return "" },
		})
		if got.Status != StatusOK || got.Code != "" {
			t.Fatalf("got %q/%q, want ok", got.Status, got.Code)
		}
	})

	for _, reason := range []DecisionReason{ReasonDecisionDisabled, ReasonDecisionBinaryMissing, ReasonDecisionModelMissing, ReasonDecisionNoCapableDevice, ReasonDecisionNoGPU, ReasonDecisionUnusable} {
		t.Run(string(reason), func(t *testing.T) {
			got := run(t, decisionEngineProbe{}, Env{
				CheckDecisionEngine: func(context.Context) DecisionReason { return reason },
			})
			if got.Status != StatusDegraded || got.Code != CodeDecisionEngineUnavailable || got.Detail["reason"] != string(reason) {
				t.Fatalf("got %q/%q/%v, want degraded/%s/%s", got.Status, got.Code, got.Detail, CodeDecisionEngineUnavailable, reason)
			}
		})
	}
}

func TestOCREngineProbe(t *testing.T) {
	t.Setenv(ocrengine.EnvRoot, t.TempDir())
	t.Setenv("LYCAON_ENGINE_ROOT", t.TempDir())
	got := run(t, ocrEngineProbe{available: ocrengine.Available}, Env{})
	switch runtime.GOOS {
	case "darwin":
		if got.Status != StatusOK || got.Code != "" {
			t.Fatalf("got %q/%q, want ok: macOS recognizes text in-process", got.Status, got.Code)
		}
	case "linux":
		if got.Status != StatusDegraded || got.Code != CodeOCREngineUnavailable || got.Detail["reason"] != ocrengine.ReasonMissing {
			t.Fatalf("got %q/%q/%v, want degraded/%s/missing without a staged engine", got.Status, got.Code, got.Detail, CodeOCREngineUnavailable)
		}
	default:
		if got.Status != StatusDegraded || got.Detail["reason"] != ocrengine.ReasonUnsupportedPlatform {
			t.Fatalf("got %q/%q/%v, want degraded/unsupported_platform", got.Status, got.Code, got.Detail)
		}
	}
}

func TestOCREngineProbeReportsTheUnavailableReason(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status Status
		detail map[string]string
	}{
		"available": {nil, StatusOK, nil},
		"altered payload": {
			fmt.Errorf("resolve: %w", &ocrengine.UnavailableError{Reason: ocrengine.ReasonDigestMismatch, Path: "/opt/painted-wolf-code/ocr/tessdata/osd.traineddata"}),
			StatusDegraded, map[string]string{"reason": ocrengine.ReasonDigestMismatch, "payload": "osd.traineddata"},
		},
		"unsupported platform": {
			&ocrengine.UnavailableError{Reason: ocrengine.ReasonUnsupportedPlatform},
			StatusDegraded, map[string]string{"reason": ocrengine.ReasonUnsupportedPlatform},
		},
		"unreadable pin": {errors.New("ocrengine: parse pin"), StatusDegraded, map[string]string{"reason": ocrengine.ReasonMissing}},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.err
			got := run(t, ocrEngineProbe{available: func() error { return err }}, Env{})
			if got.Status != tc.status || fmt.Sprint(got.Detail) != fmt.Sprint(tc.detail) {
				t.Fatalf("got %q %v, want %q %v", got.Status, got.Detail, tc.status, tc.detail)
			}
			if tc.status == StatusDegraded && got.Code != CodeOCREngineUnavailable {
				t.Fatalf("code = %q", got.Code)
			}
		})
	}
}

func TestHighestGlibcVersionComparesNumerically(t *testing.T) {
	got, ok := highestGlibcVersion([]string{"libc.so.6", "GLIBC_2.9", "GLIBC_PRIVATE", "GLIBC_2.35", "GLIBC_2.4", "GLIBC_ABI_DT_RELR"})
	if !ok || got != "2.35" {
		t.Fatalf("highestGlibcVersion = %q, %v; want 2.35", got, ok)
	}
	if got, ok := highestGlibcVersion([]string{"libc.so.6", "GLIBC_PRIVATE"}); ok {
		t.Fatalf("highestGlibcVersion without numeric versions = %q, want none", got)
	}
}
