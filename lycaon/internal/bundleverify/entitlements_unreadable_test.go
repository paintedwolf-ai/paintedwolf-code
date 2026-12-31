package bundleverify

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

type stubRunner struct {
	run func(ctx context.Context, name string, args ...string) ([]byte, []byte, error)
}

func (s stubRunner) Run(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	return s.run(ctx, name, args...)
}

func TestCheckEntitlementsReportsUnreadableDisplayAndKeepsNoHardenedRuntimeQuiet(t *testing.T) {
	t.Parallel()

	appPath := "/tmp/Test.app"
	binPath := filepath.Join(appPath, "Contents", "MacOS", "app")
	machOs := []MachOFacts{{Path: binPath}}

	t.Run("display error reports entitlement unreadable", func(t *testing.T) {
		t.Parallel()
		runner := stubRunner{
			run: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
				return nil, nil, errors.New("codesign display failed")
			},
		}
		findings := checkEntitlements(t.Context(), runner, Options{AppPath: appPath}, machOs, SeverityError)
		if len(findings) != 1 || findings[0].Code != CodeEntitlementUnreadable {
			t.Fatalf("findings = %+v, want 1 %s", findings, CodeEntitlementUnreadable)
		}
	})

	t.Run("unparseable display flags reports entitlement unreadable", func(t *testing.T) {
		t.Parallel()
		runner := stubRunner{
			run: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
				return nil, []byte("Executable=" + binPath + "\nIdentifier=test\n"), nil
			},
		}
		findings := checkEntitlements(t.Context(), runner, Options{AppPath: appPath}, machOs, SeverityError)
		if len(findings) != 1 || findings[0].Code != CodeEntitlementUnreadable {
			t.Fatalf("findings = %+v, want 1 %s", findings, CodeEntitlementUnreadable)
		}
	})

	t.Run("readable signature without hardened runtime produces no entitlement finding", func(t *testing.T) {
		t.Parallel()
		runner := stubRunner{
			run: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
				return nil, []byte("Executable=" + binPath + "\nCodeDirectory v=20400 size=100 flags=0x0(none)\n"), nil
			},
		}
		findings := checkEntitlements(t.Context(), runner, Options{AppPath: appPath}, machOs, SeverityError)
		if len(findings) != 0 {
			t.Fatalf("findings = %+v, want 0 for readable non-hardened executable", findings)
		}
	})
}
