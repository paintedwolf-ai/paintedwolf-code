package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestParseExtFlagsRejectsRemovedScopeFlag(t *testing.T) {
	_, _, err := parseExtFlags([]string{"--scope", "workspace"})
	if err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("err=%v", err)
	}
}

func TestParseExtFlagsRejectsConflictingScopeSelectors(t *testing.T) {
	_, _, err := parseExtFlags([]string{"--device", "--project", t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "context may be set once") {
		t.Fatalf("err=%v", err)
	}
}

func TestRunExtValidateRejectsPositionalArgument(t *testing.T) {
	err := runExtValidate(t.Context(), []string{"extra"})
	if err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Fatalf("err=%v", err)
	}
}

func TestExtensionCommandsRejectUnusedFlags(t *testing.T) {
	tests := []struct {
		name string
		run  func() error
		want string
	}{
		{name: "remove json", run: func() error { return runExtRemove(context.Background(), []string{"acme/x", "--json"}) }, want: "--json"},
		{name: "remove version", run: func() error { return runExtRemove(context.Background(), []string{"acme/x", "--version", "^1.0.0"}) }, want: "--version"},
		{name: "install project", run: func() error {
			return runExtInstall(context.Background(), []string{"path:pack", "--project", t.TempDir()})
		}, want: "--project"},
		{name: "project pack disable", run: func() error { return runExtDisable(context.Background(), []string{"acme/x", "--project", t.TempDir()}) }, want: "units, not packs"},
		{name: "validate ref", run: func() error { return runExtValidate(t.Context(), []string{"--ref", "main"}) }, want: "--ref"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.run()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestInspectCommandRejectsInvalidInputBeforeCatalogIO(t *testing.T) {
	for name, args := range map[string][]string{
		"missing id":       {},
		"invalid id":       {"not-an-id"},
		"unsupported flag": {"acme/pack:command", "--version", "1.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := runExtInspectCommand(t.Context(), args); err == nil {
				t.Fatal("invalid inspect invocation accepted")
			}
		})
	}
}

func TestExtensionUnitChangesStayInTheirSelectedScope(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	project := t.TempDir()
	devicePath, err := extpacks.DeviceDesiredPath()
	testutil.FailErr(t, "resolve device state", err)
	pack := t.TempDir()
	extpackstest.WriteMinimalPack(t, pack, "acme/scope-check", 1)
	units := []string{"guidance/project-note", "guidance/device-note"}
	for _, unit := range units {
		extpackstest.MustWrite(t, filepath.Join(pack, unit+".md"), "optional note\n")
	}
	testutil.FailErr(t, "install optional units", runExtInstall(t.Context(), []string{"path:" + pack}))
	check := func(deviceIDs, projectIDs []string) {
		t.Helper()
		device, err := extpacks.LoadDesiredFile(devicePath)
		testutil.FailErr(t, "read device state", err)
		local, err := extpacks.LoadSuggestionFile(extpacks.ProjectDesiredPath(project))
		testutil.FailErr(t, "read project state", err)
		if !slices.Equal(device.Disabled, deviceIDs) || !slices.Equal(local.Disabled, projectIDs) {
			t.Fatalf("disabled device %v project %v, want device %v project %v", device.Disabled, local.Disabled, deviceIDs, projectIDs)
		}
	}
	local := []string{units[0], "--project", project}
	device := []string{units[1], "--device"}
	testutil.FailErr(t, "disable for project", runExtDisable(t.Context(), local))
	check(nil, units[:1])
	testutil.FailErr(t, "disable for device", runExtDisable(t.Context(), device))
	check(units[1:2], units[:1])
	testutil.FailErr(t, "enable for project", runExtEnable(t.Context(), local))
	check(units[1:2], nil)
	testutil.FailErr(t, "enable for device", runExtEnable(t.Context(), device))
	check(nil, nil)
}
