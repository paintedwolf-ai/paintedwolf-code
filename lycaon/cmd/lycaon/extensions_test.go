package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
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

func TestWriteExtValidateTextRedactsPackDiagnosticsAndPreservesSafeFields(t *testing.T) {
	const bearerSecret = "tok_c5_validate_bearer_9911"
	const apiKeySecret = "sk_c5_validate_apikey_8822"
	const vocabSecret = "tok_c5_vocab_bearer_7733"
	const noteSecret = "sk_c5_note_apikey_6644"

	rep := &extpacks.ValidateReport{
		Packs: []extpacks.PackSummary{{ID: "acme/pack", Enabled: true, Contributing: true}},
		Diagnostics: []extpacks.Diagnostic{{
			Code:    "pack_diagnostic",
			PackID:  "acme/pack",
			UnitID:  "acme/pack:rule",
			Message: "failed auth header Authorization: Bearer " + bearerSecret + " for upstream probe",
		}},
		OK: false,
	}
	graph := contributionGraphReport{
		personas:   []string{"acme/reviewer"},
		vocabulary: []string{"unreachable rule using Bearer " + vocabSecret + " hint"},
		faults: []contribution.Fault{{
			Code:    "invalid_manifest",
			UnitID:  "acme/pack:unit",
			PackID:  "acme/pack",
			Message: "manifest rejected api_key=" + apiKeySecret + " in header",
		}},
		notes: []contribution.Note{{
			Code:    "binding_note",
			Message: "default shadowed token=" + noteSecret + " in pack",
		}},
	}

	var out bytes.Buffer
	writeExtValidateText(&out, rep, graph)
	rendered := out.String()

	for _, secret := range []string{bearerSecret, apiKeySecret, vocabSecret, noteSecret} {
		exposure.Absent(t, rendered, secret)
	}
	for _, want := range []string{
		"acme/pack",
		"pack_diagnostic",
		"persona acme/reviewer",
		"contribution invalid_manifest: acme/pack:unit:",
		"note binding_note:",
		"[REDACTED]",
		"validate: FAIL",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered validate output missing %q:\n%s", want, rendered)
		}
	}

	var jsonOut bytes.Buffer
	testutil.FailErr(t, "write validate JSON", writeExtValidateJSON(&jsonOut, rep, graph))
	rawJSON := jsonOut.String()
	for _, secret := range []string{bearerSecret, apiKeySecret, vocabSecret, noteSecret} {
		exposure.Absent(t, rawJSON, secret)
	}
	if strings.Contains(rawJSON, `"theme_contrast"`) {
		t.Fatalf("empty theme_contrast should be omitted by omitempty:\n%s", rawJSON)
	}

	var parsed struct {
		extpacks.ValidateReport
		ContributionFaults []contribution.Fault `json:"contribution_faults"`
		ContributionNotes  []contribution.Note  `json:"contribution_notes"`
		PersonaViolations  []string             `json:"persona_violations"`
		VocabularyNotes    []string             `json:"vocabulary_notes"`
	}
	testutil.FailErr(t, "unmarshal validate JSON", json.Unmarshal(jsonOut.Bytes(), &parsed))
	if parsed.OK || len(parsed.Packs) != 1 || parsed.Packs[0].ID != "acme/pack" {
		t.Fatalf("unexpected parsed validate report: %+v", parsed.ValidateReport)
	}
	if len(parsed.Diagnostics) != 1 || parsed.Diagnostics[0].Code != "pack_diagnostic" || parsed.Diagnostics[0].PackID != "acme/pack" || parsed.Diagnostics[0].UnitID != "acme/pack:rule" || !strings.Contains(parsed.Diagnostics[0].Message, "[REDACTED]") {
		t.Fatalf("unexpected parsed diagnostics: %+v", parsed.Diagnostics)
	}
	if len(parsed.PersonaViolations) != 1 || parsed.PersonaViolations[0] != "acme/reviewer" {
		t.Fatalf("persona identifier changed in JSON: %+v", parsed.PersonaViolations)
	}
	if len(parsed.VocabularyNotes) != 1 || !strings.Contains(parsed.VocabularyNotes[0], "[REDACTED]") {
		t.Fatalf("unexpected vocabulary notes: %+v", parsed.VocabularyNotes)
	}
	if len(parsed.ContributionFaults) != 1 || parsed.ContributionFaults[0].Code != "invalid_manifest" || parsed.ContributionFaults[0].UnitID != "acme/pack:unit" || parsed.ContributionFaults[0].PackID != "acme/pack" || !strings.Contains(parsed.ContributionFaults[0].Message, "[REDACTED]") {
		t.Fatalf("unexpected contribution faults: %+v", parsed.ContributionFaults)
	}
	if len(parsed.ContributionNotes) != 1 || parsed.ContributionNotes[0].Code != "binding_note" || !strings.Contains(parsed.ContributionNotes[0].Message, "[REDACTED]") {
		t.Fatalf("unexpected contribution notes: %+v", parsed.ContributionNotes)
	}
}

func TestWriteExtReloadWarningsRedactsSecretsAndPreservesSafeText(t *testing.T) {
	const secret = "tok_c5_reload_bearer_5544"
	const keySecret = "sk_c5_reload_key_4433"

	var out bytes.Buffer
	writeExtReloadWarnings(&out, []string{
		"pack acme/pack reload failed with Bearer " + secret + " on hook",
		"fallback api_key=" + keySecret + " ignored",
		"pack acme/pack refreshed 2 units",
	})
	rendered := out.String()

	exposure.Absent(t, rendered, secret)
	exposure.Absent(t, rendered, keySecret)
	for _, want := range []string{
		"warning: pack acme/pack reload failed with Bearer [REDACTED] on hook",
		"warning: fallback api_key=[REDACTED] ignored",
		"warning: pack acme/pack refreshed 2 units",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered reload warnings missing %q:\n%s", want, rendered)
		}
	}
}
