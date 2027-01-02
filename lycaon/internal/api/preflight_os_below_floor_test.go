package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/platformfloor"
	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/internal/userpath"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func loadPreflightNoticeCatalog(t *testing.T) *usernotice.Catalog {
	t.Helper()
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load host/user-notices", err)
	return usernotice.NewCatalog(cfg)
}

func TestPreflightProbeWireSelectsOSBelowFloorTierAndComponent(t *testing.T) {
	act := &Activity{
		responses: &httpio.Responder{Notices: loadPreflightNoticeCatalog(t)},
	}
	facts := preflight.HostFacts{
		OSName:      runtime.GOOS,
		OSFloor:     platformfloor.HostOSMin(),
		Arch:        runtime.GOARCH,
		SessionMode: "agent",
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	cases := []struct {
		name             string
		status           preflight.Status
		detail           map[string]string
		wantTier         wire.NoticeTier
		wantScope        wire.NoticeScope
		wantResolution   string
		wantCatastrophic bool
		wantComponent    string
		wantReason       string
		wantMessageParts []string
	}{
		{
			name:             "macos below floor",
			status:           preflight.StatusBlocked,
			detail:           map[string]string{"reason": preflight.ReasonOSBelowFloor, "component": "macos", "want": "13.0", "got": "12.7"},
			wantTier:         wire.NoticeTierCatastrophic,
			wantScope:        wire.NoticeScopeApp,
			wantResolution:   preflight.ReasonOSBelowFloor,
			wantCatastrophic: true,
			wantComponent:    "macos",
			wantReason:       preflight.ReasonOSBelowFloor,
			wantMessageParts: []string{"macOS", "13.0", "12.7"},
		},
		{
			name:             "macos unreadable",
			status:           preflight.StatusDegraded,
			detail:           map[string]string{"reason": preflight.ReasonOSUnreadable, "component": "macos"},
			wantTier:         wire.NoticeTierNonCatastrophic,
			wantScope:        wire.NoticeScopeApp,
			wantResolution:   preflight.ReasonOSUnreadable,
			wantCatastrophic: false,
			wantComponent:    "macos",
			wantReason:       preflight.ReasonOSUnreadable,
			wantMessageParts: []string{"macOS"},
		},
		{
			name:             "kernel below floor",
			status:           preflight.StatusBlocked,
			detail:           map[string]string{"reason": preflight.ReasonOSBelowFloor, "component": "kernel", "want": "6.2", "got": "5.15.0"},
			wantTier:         wire.NoticeTierCatastrophic,
			wantScope:        wire.NoticeScopeApp,
			wantResolution:   preflight.ReasonOSBelowFloor,
			wantCatastrophic: true,
			wantComponent:    "kernel",
			wantReason:       preflight.ReasonOSBelowFloor,
			wantMessageParts: []string{"Linux kernel", "6.2", "5.15.0"},
		},
		{
			name:             "kernel unreadable",
			status:           preflight.StatusDegraded,
			detail:           map[string]string{"reason": preflight.ReasonOSUnreadable, "component": "kernel"},
			wantTier:         wire.NoticeTierNonCatastrophic,
			wantScope:        wire.NoticeScopeApp,
			wantResolution:   preflight.ReasonOSUnreadable,
			wantCatastrophic: false,
			wantComponent:    "kernel",
			wantReason:       preflight.ReasonOSUnreadable,
			wantMessageParts: []string{"kernel"},
		},
		{
			name:             "glibc below floor",
			status:           preflight.StatusBlocked,
			detail:           map[string]string{"reason": preflight.ReasonOSBelowFloor, "component": "glibc", "want": "2.39", "got": "2.31"},
			wantTier:         wire.NoticeTierCatastrophic,
			wantScope:        wire.NoticeScopeApp,
			wantResolution:   preflight.ReasonOSBelowFloor,
			wantCatastrophic: true,
			wantComponent:    "glibc",
			wantReason:       preflight.ReasonOSBelowFloor,
			wantMessageParts: []string{"glibc", "2.39", "2.31"},
		},
		{
			name:             "glibc unreadable",
			status:           preflight.StatusDegraded,
			detail:           map[string]string{"reason": preflight.ReasonOSUnreadable, "component": "glibc"},
			wantTier:         wire.NoticeTierNonCatastrophic,
			wantScope:        wire.NoticeScopeApp,
			wantResolution:   preflight.ReasonOSUnreadable,
			wantCatastrophic: false,
			wantComponent:    "glibc",
			wantReason:       preflight.ReasonOSUnreadable,
			wantMessageParts: []string{"glibc"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe := act.preflightProbeWire(preflight.Result{
				ID:     "os_version",
				Status: tc.status,
				Code:   preflight.CodeOSBelowFloor,
				Detail: tc.detail,
			}, facts, now)

			if probe.Code != preflight.CodeOSBelowFloor {
				t.Fatalf("code = %q, want %q", probe.Code, preflight.CodeOSBelowFloor)
			}
			if probe.Detail["component"] != tc.wantComponent {
				t.Fatalf("detail component = %q, want %q", probe.Detail["component"], tc.wantComponent)
			}
			if probe.Detail["reason"] != tc.wantReason {
				t.Fatalf("detail reason = %q, want %q", probe.Detail["reason"], tc.wantReason)
			}
			if probe.Tier != tc.wantTier {
				t.Fatalf("tier = %q, want %q", probe.Tier, tc.wantTier)
			}
			if probe.Scope != tc.wantScope {
				t.Fatalf("scope = %q, want %q", probe.Scope, tc.wantScope)
			}
			if probe.Resolution != tc.wantResolution {
				t.Fatalf("resolution = %q, want %q", probe.Resolution, tc.wantResolution)
			}
			if (probe.CatastrophicDetail != nil) != tc.wantCatastrophic {
				t.Fatalf("catastrophic_detail present = %v, want %v", probe.CatastrophicDetail != nil, tc.wantCatastrophic)
			}
			if probe.Title == "" || probe.Message == "" || probe.SuggestedAction == "" {
				t.Fatalf("rendered copy has empty field: title=%q message=%q action=%q", probe.Title, probe.Message, probe.SuggestedAction)
			}
			if strings.Contains(probe.Title, "{{") || strings.Contains(probe.Message, "{{") || strings.Contains(probe.SuggestedAction, "{{") {
				t.Fatalf("unrendered template token in probe copy: %+v", probe)
			}
			for _, part := range tc.wantMessageParts {
				if !strings.Contains(probe.Message, part) {
					t.Errorf("message %q missing %q", probe.Message, part)
				}
			}
		})
	}

	t.Run("missing reason leaves tier empty", func(t *testing.T) {
		probe := act.preflightProbeWire(preflight.Result{
			ID:     "os_version",
			Status: preflight.StatusBlocked,
			Code:   preflight.CodeOSBelowFloor,
			Detail: map[string]string{"component": "kernel"},
		}, facts, now)
		if probe.Tier != "" || probe.Resolution != "" || probe.CatastrophicDetail != nil {
			t.Fatalf("missing reason unexpectedly resolved placement: tier=%q resolution=%q catastrophic=%v",
				probe.Tier, probe.Resolution, probe.CatastrophicDetail != nil)
		}
	})
}

func TestHandlePreflightOSVersionTiersAndHealthyControl(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, "config")
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", configDir)

	catalog := loadPreflightNoticeCatalog(t)
	osOK := func() (string, error) { return platformfloor.HostOSMin(), nil }
	libcOK := func() (string, error) { return platformfloor.LinuxGlibcMin(), nil }

	runPreflight := func(t *testing.T, osVer, libcVer func() (string, error)) wire.PreflightProbe {
		t.Helper()
		act := &Activity{
			responses: &httpio.Responder{Notices: catalog},
			preflightEnv: preflight.Env{
				ConfigDir:                  configDir,
				UserPathSource:             userpath.SourceConfigured,
				FreeBytes:                  func(string) (uint64, error) { return 10 << 30, nil },
				OSProductVer:               osVer,
				LibcVersion:                libcVer,
				ProviderCount:              func() int { return 1 },
				ResolveGitEngine:           func() error { return nil },
				ResolveScanner:             func() (string, string, error) { return "/bin/true", "", nil },
				CheckBrowser:               func(context.Context) (preflight.BrowserReason, error) { return "", nil },
				CheckDecisionEngine:        func(context.Context) preflight.DecisionReason { return "" },
				LiteSlotUnavailable:        func() (bool, map[string]string) { return false, nil },
				ExtensionRecoveryConflicts: func() []string { return nil },
			},
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/preflight", nil)
		act.handlePreflight(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/preflight status = %d, want 200", rec.Code)
		}
		var report wire.PreflightReport
		testutil.FailErr(t, "decode preflight report", json.Unmarshal(rec.Body.Bytes(), &report))
		for _, p := range report.Probes {
			if p.ID == "os_version" {
				return p
			}
		}
		t.Fatal("preflight report missing os_version probe")
		return wire.PreflightProbe{}
	}

	t.Run("healthy control", func(t *testing.T) {
		probe := runPreflight(t, osOK, libcOK)
		if probe.Status != string(preflight.StatusOK) || probe.Code != "" || probe.Tier != "" || probe.Resolution != "" || probe.CatastrophicDetail != nil {
			t.Fatalf("healthy os_version probe = %+v", probe)
		}
	})

	t.Run("host OS below floor", func(t *testing.T) {
		probe := runPreflight(t, func() (string, error) { return "1.9", nil }, libcOK)
		if probe.Status != string(preflight.StatusBlocked) || probe.Code != preflight.CodeOSBelowFloor {
			t.Fatalf("probe status/code = %q/%q, want blocked/%s", probe.Status, probe.Code, preflight.CodeOSBelowFloor)
		}
		if probe.Detail["reason"] != preflight.ReasonOSBelowFloor {
			t.Fatalf("detail reason = %q, want %q", probe.Detail["reason"], preflight.ReasonOSBelowFloor)
		}
		if probe.Tier != wire.NoticeTierCatastrophic || probe.Scope != wire.NoticeScopeApp || probe.Resolution != preflight.ReasonOSBelowFloor {
			t.Fatalf("placement = tier:%q scope:%q resolution:%q", probe.Tier, probe.Scope, probe.Resolution)
		}
		if probe.CatastrophicDetail == nil {
			t.Fatal("below-floor OS probe missing catastrophic_detail")
		}
	})

	t.Run("host OS unreadable", func(t *testing.T) {
		probe := runPreflight(t, func() (string, error) { return "", errors.New("version unreadable") }, libcOK)
		if probe.Status != string(preflight.StatusDegraded) || probe.Code != preflight.CodeOSBelowFloor {
			t.Fatalf("probe status/code = %q/%q, want degraded/%s", probe.Status, probe.Code, preflight.CodeOSBelowFloor)
		}
		if probe.Detail["reason"] != preflight.ReasonOSUnreadable {
			t.Fatalf("detail reason = %q, want %q", probe.Detail["reason"], preflight.ReasonOSUnreadable)
		}
		if probe.Tier != wire.NoticeTierNonCatastrophic || probe.Scope != wire.NoticeScopeApp || probe.Resolution != preflight.ReasonOSUnreadable {
			t.Fatalf("placement = tier:%q scope:%q resolution:%q", probe.Tier, probe.Scope, probe.Resolution)
		}
		if probe.CatastrophicDetail != nil {
			t.Fatalf("unreadable OS probe unexpectedly populated catastrophic_detail: %+v", probe.CatastrophicDetail)
		}
	})

	t.Run("glibc below floor", func(t *testing.T) {
		probe := runPreflight(t, osOK, func() (string, error) { return "2.17", nil })
		if probe.Status != string(preflight.StatusBlocked) || probe.Code != preflight.CodeOSBelowFloor {
			t.Fatalf("probe status/code = %q/%q, want blocked/%s", probe.Status, probe.Code, preflight.CodeOSBelowFloor)
		}
		if probe.Detail["component"] != "glibc" || probe.Detail["reason"] != preflight.ReasonOSBelowFloor {
			t.Fatalf("detail = %v, want component=glibc reason=%s", probe.Detail, preflight.ReasonOSBelowFloor)
		}
		if probe.Tier != wire.NoticeTierCatastrophic || probe.Scope != wire.NoticeScopeApp || probe.Resolution != preflight.ReasonOSBelowFloor {
			t.Fatalf("placement = tier:%q scope:%q resolution:%q", probe.Tier, probe.Scope, probe.Resolution)
		}
		if probe.CatastrophicDetail == nil {
			t.Fatal("below-floor glibc probe missing catastrophic_detail")
		}
	})

	t.Run("glibc unreadable", func(t *testing.T) {
		probe := runPreflight(t, osOK, func() (string, error) { return "", errors.New("libc unreadable") })
		if probe.Status != string(preflight.StatusDegraded) || probe.Code != preflight.CodeOSBelowFloor {
			t.Fatalf("probe status/code = %q/%q, want degraded/%s", probe.Status, probe.Code, preflight.CodeOSBelowFloor)
		}
		if probe.Detail["component"] != "glibc" || probe.Detail["reason"] != preflight.ReasonOSUnreadable {
			t.Fatalf("detail = %v, want component=glibc reason=%s", probe.Detail, preflight.ReasonOSUnreadable)
		}
		if probe.Tier != wire.NoticeTierNonCatastrophic || probe.Scope != wire.NoticeScopeApp || probe.Resolution != preflight.ReasonOSUnreadable {
			t.Fatalf("placement = tier:%q scope:%q resolution:%q", probe.Tier, probe.Scope, probe.Resolution)
		}
		if probe.CatastrophicDetail != nil {
			t.Fatalf("unreadable glibc probe unexpectedly populated catastrophic_detail: %+v", probe.CatastrophicDetail)
		}
	})
}
