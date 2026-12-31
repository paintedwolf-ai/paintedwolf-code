package contract

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// TestUserNoticeVisibleEntriesRenderClean covers every conditional fixture branch.
func TestUserNoticeVisibleEntriesRenderClean(t *testing.T) {
	t.Parallel()
	cfg := loadUserNoticeConfig(t)
	catalog := usernotice.NewCatalog(cfg)

	for code, entry := range cfg.UserNotices {
		if !entry.IsUserVisible() {
			continue
		}
		for _, ctx := range scenarioVarSetsForEntry(entry) {
			copy := catalog.RenderWire(code, ctx.vars)
			blob := strings.Join([]string{copy.Title, copy.Message, copy.SuggestedAction}, "\n")
			if strings.TrimSpace(copy.Title) == "" || strings.TrimSpace(copy.Message) == "" {
				t.Fatalf("%s scenario %q: RenderWire produced empty title/message: %#v", code, ctx.id, copy)
			}
			if strings.TrimSpace(copy.SuggestedAction) == "" {
				t.Fatalf("%s scenario %q: RenderWire produced empty suggested_action", code, ctx.id)
			}
			if strings.Contains(blob, "{{") || strings.Contains(blob, "{%") {
				t.Fatalf("%s scenario %q: unrendered template in copy: %q", code, ctx.id, blob)
			}
		}
	}
}

func TestUserNoticeContextSchemaDocumented(t *testing.T) {
	cfg := loadUserNoticeConfig(t)
	promptFixtures := contextFromPromptErrorFixtures()
	preflightFixtures := preflightDetailFixtures(t)

	var violations []string
	for code, entry := range cfg.UserNotices {
		keys := contextSchemaKeys(entry)
		if len(keys) == 0 {
			continue
		}
		// HTTP handler details have their own contract.
		if len(entry.Surfaces) == 1 && entry.HasSurface("http") {
			continue
		}
		fixture, ok := preflightFixtures[code]
		producer := "probe Detail"
		if code == string(wire.NoticeCodeCoordinatorNotContinued) {
			fixture, ok = usernotice.ContinuationContext(string(wire.ContinuationReasonNoOpenRequest), wire.ContinuationActionPlanApproval), true
			producer = "ContinuationContext"
		} else if !entry.HasSurface("preflight") {
			fixture, ok = promptFixtures[code]
			producer = "ContextFromPromptError"
		}
		if !ok {
			violations = append(violations, code+": context_schema declared but no "+producer+" fixture in contract test")
			continue
		}
		for _, key := range keys {
			if _, ok := fixture[key]; !ok {
				violations = append(violations, code+": context_schema key "+key+" never emitted by "+producer+" fixture")
			}
		}
	}
	contractcheck.FailViolations(t, "user notice context_schema drift", violations)
}

// TestPreflightDetailFixturesIsolateFromHome verifies that real preflight
// probes run in a private temp directory per invocation and leave preexisting
// files under $HOME untouched through fixture creation, execution, and cleanup.
func TestPreflightDetailFixturesIsolateFromHome(t *testing.T) {
	synthHome := t.TempDir()
	t.Setenv("HOME", synthHome)

	legacyDir := filepath.Join(synthHome, ".config", "lycaon-usernotice-context")
	sentinelPath := filepath.Join(legacyDir, "sentinel.txt")
	const wantSentinel = "preexisting-user-content"
	contractcheck.FailErr(t, "create synthetic home legacy config dir", os.MkdirAll(legacyDir, 0o700))
	contractcheck.FailErr(t, "write synthetic home sentinel", os.WriteFile(sentinelPath, []byte(wantSentinel), 0o600))

	snapshotTree := func(stage string) map[string]string {
		t.Helper()
		entries := map[string]string{}
		err := filepath.WalkDir(synthHome, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(synthHome, path)
			if err != nil {
				return err
			}
			if d.IsDir() {
				entries[rel] = "<dir>"
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entries[rel] = string(data)
			return nil
		})
		contractcheck.FailErr(t, stage+": walk synthetic home", err)
		return entries
	}
	wantHomeTree := snapshotTree("initial")

	checkHomeUnchanged := func(stage string) {
		t.Helper()
		gotTree := snapshotTree(stage)
		if len(gotTree) != len(wantHomeTree) {
			t.Fatalf("%s: synthetic home tree changed: got %v want %v", stage, gotTree, wantHomeTree)
		}
		for k, wantVal := range wantHomeTree {
			if gotVal, ok := gotTree[k]; !ok || gotVal != wantVal {
				t.Fatalf("%s: synthetic home entry %q = %q (ok=%v), want %q", stage, k, gotVal, ok, wantVal)
			}
		}
	}

	var dirs []string
	for _, name := range []string{"first", "second"} {
		var tempDir string
		t.Run(name, func(t *testing.T) {
			rec := &recordingTempDirT{t: t}
			fixtures := preflightDetailFixtures(rec)
			if len(rec.dirs) != 1 {
				t.Fatalf("%s: preflightDetailFixtures requested %d temp dirs (%v), want 1", name, len(rec.dirs), rec.dirs)
			}
			tempDir = rec.dirs[0]
			rel, relErr := filepath.Rel(synthHome, tempDir)
			if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				t.Fatalf("%s: fixture TempDir %q resides inside synthetic HOME %q", name, tempDir, synthHome)
			}

			envs := preflightFixtureEnvs(tempDir)
			if len(envs) == 0 {
				t.Fatalf("%s: expected non-empty preflight fixture envs", name)
			}
			for i, env := range envs {
				envRel, err := filepath.Rel(tempDir, env.ConfigDir)
				if err != nil || envRel == ".." || strings.HasPrefix(envRel, ".."+string(filepath.Separator)) {
					t.Fatalf("%s: env[%d].ConfigDir %q escapes private root %q", name, i, env.ConfigDir, tempDir)
				}
			}

			fixtureConfigDir := envs[0].ConfigDir
			if info, err := os.Stat(fixtureConfigDir); err != nil || !info.IsDir() {
				t.Fatalf("%s: real configDirProbe did not create private dir %q (err=%v)", name, fixtureConfigDir, err)
			}

			for _, code := range []string{
				preflight.CodeOSBelowFloor,
				preflight.CodeDiskSpaceLow,
				preflight.CodeHostFileLimitReached,
				preflight.CodeLiteUnavailable,
			} {
				if len(fixtures[code]) == 0 {
					t.Fatalf("%s: real preflight probes emitted no detail for %s", name, code)
				}
			}

			checkHomeUnchanged(name + " during subtest")
		})

		if _, err := os.Stat(tempDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: subtest TempDir %q still present after cleanup (err=%v)", name, tempDir, err)
		}
		checkHomeUnchanged(name + " after subtest cleanup")
		dirs = append(dirs, tempDir)
	}

	if dirs[0] == dirs[1] {
		t.Fatalf("distinct invocations reused temp dir %q", dirs[0])
	}
}

type recordingTempDirT struct {
	t    *testing.T
	dirs []string
}

func (r *recordingTempDirT) Helper() { r.t.Helper() }

func (r *recordingTempDirT) TempDir() string {
	dir := r.t.TempDir()
	r.dirs = append(r.dirs, dir)
	return dir
}

func TestUserNoticeDefaultsRender(t *testing.T) {
	cfg := loadUserNoticeConfig(t)
	catalog := usernotice.NewCatalog(cfg)
	def := catalog.RenderWire("totally_unknown_code", nil)
	if def.Title != cfg.Defaults.Title {
		t.Fatalf("defaults title = %q want %q", def.Title, cfg.Defaults.Title)
	}
}

func TestUserNoticeUseDefaultsEntriesRenderDefaults(t *testing.T) {
	cfg := loadUserNoticeConfig(t)
	catalog := usernotice.NewCatalog(cfg)
	for code, entry := range cfg.UserNotices {
		if !entry.UsesDefaults() {
			continue
		}
		got := catalog.RenderWire(code, nil)
		want := catalog.RenderWire("totally_unknown_code", nil)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s use_defaults RenderWire = %#v want defaults %#v", code, got, want)
		}
	}
}

type scenarioVarSet struct {
	id   string
	vars map[string]any
}

// scenarioVarSetsForEntry returns one var set per declared fixture, so callers
// exercise every branch a conditional template can take. An entry with no
// fixtures still yields one empty set, which is the "no vars" case.
func scenarioVarSetsForEntry(entry usernotice.Entry) []scenarioVarSet {
	if len(entry.Scenarios) == 0 {
		return []scenarioVarSet{{id: "(none)"}}
	}
	out := make([]scenarioVarSet, 0, len(entry.Scenarios))
	for _, sc := range entry.Scenarios {
		out = append(out, scenarioVarSet{id: sc.ID, vars: sc.Vars})
	}
	return out
}

// contextSchemaKeys returns every documented context key. Required keys count
// too: a discriminator is required, and an unsupplied discriminator would leave
// the notice with no resolvable tier.
func contextSchemaKeys(entry usernotice.Entry) []string {
	if entry.ContextSchema == nil {
		return nil
	}
	var out []string
	for _, group := range []string{"required", "optional"} {
		raw, ok := entry.ContextSchema[group]
		if !ok {
			continue
		}
		list, ok := raw.([]any)
		if !ok {
			continue
		}
		for _, item := range list {
			s, ok := item.(string)
			if ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}
