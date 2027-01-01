package settings_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/webresearch"
)

// openSettings is one device settings store under test: what it makes of the
// edit by hand, and a save of a different setting.
type openSettings struct {
	edited func() bool
	save   func() error
	saved  func() bool
}

func opened[S any](open func(string) (S, error), use func(S) openSettings) func(*testing.T, string) openSettings {
	return func(t *testing.T, path string) openSettings {
		t.Helper()
		store, err := open(path)
		testutil.FailErr(t, "open the settings", err)
		return use(store)
	}
}

// Every settings file of the device can be edited while the host runs: the edit
// counts at once, and a save of another setting keeps it.
func TestAnEditByHandCountsAtOnceAndSurvivesASave(t *testing.T) {
	t.Parallel()
	surfaces := projectcontrib.Registry()
	for name, tc := range map[string]struct {
		edit string
		open func(*testing.T, string) openSettings
	}{
		"limits": {"max_iterations: 77\n", opened(settings.NewLimitsStoreAt, func(s *settings.LimitsStore) openSettings {
			get := func() settings.SessionLimits { return s.Get(llm.SettingsScopeGlobal, "") }
			return openSettings{
				edited: func() bool { return get().MaxIterations == 77 },
				save: func() error {
					return s.UpdateGlobal(func(lim settings.SessionLimits) settings.SessionLimits {
						lim.LLMTurnTimeoutSec = 1234
						return lim
					})
				},
				saved: func() bool { return get().LLMTurnTimeoutSec == 1234 },
			}
		})},
		"approvals": {"approval_posture: strict\n", opened(settings.NewApprovalStoreAt, func(s *settings.ApprovalStore) openSettings {
			return openSettings{
				edited: func() bool { return s.Posture() == gate.PostureStrict },
				save: func() error {
					return s.SetHostResourceRule(llm.SettingsScopeGlobal, "", "docker", settings.ApprovalEffectDeny)
				},
				saved: func() bool { return len(s.OverlayRules()) == 1 },
			}
		})},
		"pricing": {"cost_tracking_enabled: false\n", opened(settings.NewPricingStoreAt, func(s *settings.PricingStore) openSettings {
			enabled := func() (count int) {
				for _, source := range s.Effective().Sources {
					if source.Enabled {
						count++
					}
				}
				return count
			}
			return openSettings{
				edited: func() bool { return !s.Effective().CostTrackingEnabled },
				save: func() error {
					return s.UpdateGlobal(func(current settings.PricingEffective) settings.PricingUserOverlay {
						next := settings.PricingUserOverlay{CostTrackingEnabled: &current.CostTrackingEnabled}
						for i, source := range current.Sources {
							next.Sources = append(next.Sources, settings.PricingSourcePref{ID: source.ID, Enabled: i == 0})
						}
						return next
					})
				},
				saved: func() bool { return enabled() == 1 },
			}
		})},
		"security scanners": {"source_verify: content\n", opened(settings.NewSecurityScannersStoreAt, func(s *settings.SecurityScannersStore) openSettings {
			return openSettings{
				edited: func() bool { return s.Effective().SourceVerify == settings.SourceVerifyContent },
				save: func() error {
					return s.UpdateGlobal(func(overlay *settings.SecurityScannersUserOverlay) { overlay.Enabled = new(false) })
				},
				saved: func() bool { return !s.Effective().Enabled },
			}
		})},
		"project content": {"enabled: {" + surfaces[0].ID + ": false}\n", opened(settings.NewTrustSurfacesStoreAt, func(s *settings.TrustSurfacesStore) openSettings {
			return openSettings{
				edited: func() bool { return !s.DeviceEnabled(surfaces[0].ID) },
				save:   func() error { return s.PutEnabled(map[string]bool{surfaces[1].ID: false}) },
				saved:  func() bool { return !s.DeviceEnabled(surfaces[1].ID) },
			}
		})},
		"web research": {"guess_domains: false\n", opened(webresearch.OpenConfigStore, func(s *webresearch.ConfigStore) openSettings {
			return openSettings{
				edited: func() bool { return !s.GuessDomains() },
				save:   func() error { return s.ApplyPrefs(nil, nil, new(false), nil) },
				saved:  func() bool { return !s.SearchEnabled() },
			}
		})},
		"power": {"keep_awake_while_working: false\n", opened(settings.OpenPowerStore, func(s *settings.PowerStore) openSettings {
			return openSettings{edited: func() bool { return !s.KeepAwakeWhileWorking() }}
		})},
		"file summaries": {"enabled: false\n", opened(settings.NewFileSummariesStoreAt, func(s *settings.FileSummariesStore) openSettings {
			return openSettings{edited: func() bool { return !s.Enabled() }}
		})},
		"review": {"review_paths: [{path: docs/**}]\n", opened(settings.NewReviewStoreAt, func(s *settings.ReviewStore) openSettings {
			snap, err := s.Snapshot(llm.SettingsScopeGlobal, "")
			testutil.FailErr(t, "read the review rules", err)
			return openSettings{edited: func() bool {
				now, err := s.Snapshot(llm.SettingsScopeGlobal, "")
				return err == nil && now.Revision != snap.Revision
			}}
		})},
		"check command": {"test: make check\n", opened(func(path string) (*settings.VerifyStore, error) {
			return settings.NewVerifyStoreAt(path, path+".detected")
		}, func(s *settings.VerifyStore) openSettings {
			return openSettings{edited: func() bool { return s.Get(llm.SettingsScopeGlobal, "").Test == "make check" }}
		})},
		"models": {"lite: {provider_id: own, model: small}\n", opened(llm.NewPolicyStoreAt, func(s *llm.PolicyStore) openSettings {
			return openSettings{edited: func() bool {
				policy, err := s.Overlay(llm.SettingsScopeGlobal, "")
				return err == nil && policy.Lite == llm.ModelRef{ProviderID: "own", Model: "small"}
			}}
		})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "settings.yaml")
			store := tc.open(t, path)
			if store.edited() {
				t.Fatal("the edit changes nothing")
			}
			testutil.FailErr(t, "edit by hand", os.WriteFile(path, []byte(tc.edit), 0o600))
			if !store.edited() {
				t.Fatal("the edit does not count")
			}
			if store.save == nil {
				return
			}
			testutil.FailErr(t, "save", store.save())
			if again := tc.open(t, path); !store.edited() || !store.saved() || !again.edited() || !again.saved() {
				t.Fatalf("after the save: edited %t, saved %t; opened again: edited %t, saved %t", store.edited(), store.saved(), again.edited(), again.saved())
			}
		})
	}
}
