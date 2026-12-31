package releasecontract

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func writeReleaseTree(t *testing.T, repo string, files treeRelease) {
	t.Helper()
	for rel, data := range files {
		target := filepath.Join(repo, filepath.FromSlash(rel))
		testutil.FailErr(t, "create release tree", os.MkdirAll(filepath.Dir(target), 0o750))
		testutil.FailErr(t, "write release tree", os.WriteFile(target, data, 0o600))
	}
}

func TestReleasedWorkflowRequiresPreservedBytesAndAdvancingVersions(t *testing.T) {
	for _, tc := range []struct {
		name, change, want string
		archive, remove    bool
	}{
		{name: "unchanged"},
		{name: "copy without version", change: "copy", want: "without a version bump"},
		{name: "new version without archive", change: "2.0.0", want: "archive"},
		{name: "archived version", change: "2.0.0", archive: true},
		{name: "version downgrade", change: "0.9.0", archive: true, want: "advance beyond"},
		{name: "removed with archive", archive: true, remove: true},
		{name: "removed without archive", remove: true, want: "archive"},
		{name: "altered archive", change: "bad archive", archive: true, remove: true, want: "differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := committedRelease(t)
			repo := t.TempDir()
			writeReleaseTree(t, repo, release)
			live := filepath.Join(repo, filepath.FromSlash(securityPack), "workflows", "security-survey", "workflow.yaml")
			if tc.archive {
				_, err := seal(release, securityPack, "security-survey", filepath.Join(repo, filepath.FromSlash(securityPack)), false)
				testutil.FailErr(t, "seal baseline", err)
			}
			switch tc.change {
			case "copy":
				file := filepath.Join(repo, filepath.FromSlash(securityPack), "guidance", "coordinator-security-plan.md")
				testutil.FailErr(t, "change live guidance", os.WriteFile(file, []byte("changed\n"), 0o600))
			case "2.0.0", "0.9.0":
				raw, err := os.ReadFile(live)
				testutil.FailErr(t, "read live manifest", err)
				testutil.FailErr(t, "advance live version", os.WriteFile(live, bytes.ReplaceAll(raw, []byte("version: 1.0.0"), []byte("version: "+tc.change)), 0o600))
			case "bad archive":
				file := filepath.Join(repo, filepath.FromSlash(securityPack), "archive", "security-survey", "1.0.0", "guidance", "coordinator-security-plan.md")
				testutil.FailErr(t, "alter archive", os.WriteFile(file, []byte("changed\n"), 0o600))
			}
			if tc.remove {
				testutil.FailErr(t, "remove live workflow", os.Remove(live))
			}
			err := checkReleasedWorkflow(release, repo, securityPack, "security-survey")
			if tc.want == "" {
				testutil.FailErr(t, "check preserved workflow", err)
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("check=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestCheckAllDiscoversStableWorkflowBaselines(t *testing.T) {
	repo := t.TempDir()
	files := committedRelease(t)
	const migrationRegistry = "package migrations\n\ntype Step struct{ ID, Checksum string }\n\nvar Registry = []Step{\n\t{ID: \"20260101_init\", Checksum: \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"},\n}\n"
	files["VERSION"] = []byte("1.0.1\n")
	files["lycaon/internal/db/migrations/registry.go"] = []byte(migrationRegistry)
	files["lycaon/internal/extpacks/manifest.go"] = []byte(`package extpacks; const ExtensionAPIVersion="1.1.0"`)
	facts, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "config/packs/painted-wolf/platform/host/anchors/oar-profile.yaml"))
	testutil.FailErr(t, "read valid host fact vocabulary", err)
	files[capabilityPath] = facts
	files["schemas/guidance_registry.json"] = []byte(`{"hint_codes":{}}`)
	files["schemas/agent-public-retirements.json"] = []byte(`{"format_version":2,"vocabularies":{"host_facts":{},"tools":{},"workflow_terms":{},"anchors":{},"themes":{},"theme_keys":{},"virtual_roots":{}}}`)
	for rel, raw := range publicVocabularyFixture() {
		files[rel] = raw
	}
	files[securityPack+"/extension.yaml"] = []byte("manifest_version: 1\nid: painted-wolf/security-survey\nname: Security survey\nversion: 1.0.0\ncompatibility:\n  extension_api: '^1.1.0'\n")
	writeReleaseTree(t, repo, files)
	gittest.InitCommit(t, repo, "released workflow")
	var report bytes.Buffer
	if err := CheckCompatibility(t.Context(), repo, "", &report); err == nil || !strings.Contains(err.Error(), "no stable") {
		t.Fatalf("missing baseline: %v", err)
	}
	for _, tag := range []string{"v0.9.0", "v1.0.0-rc.1", "v1.0.1-rc.1", "v1.0.1"} {
		gittest.Run(t, repo, "tag", tag)
	}
	report.Reset()
	testutil.FailErr(t, "stable check", CheckCompatibility(t.Context(), repo, "", &report))
	if got := report.String(); !strings.Contains(got, "v1.0.1 ") || !strings.Contains(got, "security-survey/security-survey") || strings.Contains(got, "Stable baseline: v0.9.0") || strings.Contains(got, "Stable baseline: v1.0.1-rc.1") {
		t.Fatalf("wrong baseline discovery: %s", got)
	}
	versions, err := ReleasedVersions(t.Context(), repo)
	testutil.FailErr(t, "list released versions", err)
	if !slices.Equal(versions, []string{"1.0.1-rc.1", "1.0.1"}) {
		t.Fatalf("released versions = %q", versions)
	}
	testutil.FailErr(t, "published migration check", CheckPublishedMigrations(t.Context(), repo, versions))
	registryPath := filepath.Join(repo, "lycaon", "internal", "db", "migrations", "registry.go")
	testutil.FailErr(t, "drop published migration", os.WriteFile(registryPath, []byte("package migrations\n"), 0o600))
	if err := CheckPublishedMigrations(t.Context(), repo, versions); err == nil || !strings.Contains(err.Error(), "20260101_init") {
		t.Fatalf("missing published migration err = %v, want error naming 20260101_init", err)
	}
	testutil.FailErr(t, "restore published migration", os.WriteFile(registryPath, []byte(migrationRegistry), 0o600))
	for _, invalid := range [][]string{{"0.9.0"}, {"invalid"}, {"1.0.2"}} {
		if err := CheckPublishedMigrations(t.Context(), repo, invalid); err == nil {
			t.Fatalf("accepted published sources %q", invalid)
		}
	}
	testutil.FailErr(t, "change candidate guidance", os.WriteFile(filepath.Join(repo, filepath.FromSlash(securityPack), "guidance", "coordinator-security-plan.md"), []byte("drift\n"), 0o600))
	report.Reset()
	if err := CheckCompatibility(t.Context(), repo, "", &report); err == nil || !strings.Contains(err.Error(), "without a version bump") || !strings.Contains(report.String(), "(dirty)") {
		t.Fatalf("drift: %v report=%s", err, &report)
	}
}

func TestWorkflowPathDiscovery(t *testing.T) {
	for _, rel := range []string{"", "other/workflows/a/workflow.yaml", packsRoot + "/acme/kit/workflows/_templates/a/workflow.yaml", packsRoot + "/acme/kit/archive/a/1.0.0/workflow.yaml"} {
		if _, _, ok := workflowPath(rel); ok {
			t.Fatalf("not a live workflow: %s", rel)
		}
	}
	pack, id, ok := workflowPath(packsRoot + "/acme/kit/workflows/repair/workflow.yaml")
	if !ok || pack != packsRoot+"/acme/kit" || id != "repair" {
		t.Fatalf("workflow path: %s %s %v", pack, id, ok)
	}
}

func TestCheckBundledReleaseCompatibilityFromStablePatch(t *testing.T) {
	root := configlayout.FindModuleRoot()
	if root == "" {
		t.Fatal("module root not found")
	}
	var report bytes.Buffer
	testutil.FailErr(t, "check bundled release contracts", CheckCompatibility(t.Context(), filepath.Dir(root), "v1.0.1", &report))
	if !strings.Contains(report.String(), "Stable baseline: v1.0.1 ") {
		t.Fatalf("missing released baseline: %s", &report)
	}
}

func TestMigrationChecksumsKeepsFirstErrorAcrossLaterValidSteps(t *testing.T) {
	source := treeRelease{
		"lycaon/internal/db/migrations/steps.go": []byte(`package migrations

type Step struct{ ID, Checksum string }

var first = Step{ID: "dup_step", Checksum: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
var second = Step{ID: "dup_step", Checksum: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
var third = Step{ID: "valid_later", Checksum: "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"}
`),
	}
	if _, err := migrationChecksums(source); err == nil || !strings.Contains(err.Error(), "duplicate migration identity dup_step") {
		t.Fatalf("migrationChecksums err = %v, want duplicate migration identity dup_step", err)
	}
}
