package main

import (
	"github.com/lycaon/lycaon/internal/configlayout"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func loadBundled(t *testing.T) (Config, *toolschema.Config, map[string]toolRetirement) {
	t.Helper()
	root := configlayout.FindModuleRoot()
	schemas, err := toolschema.LoadSchemaDirWithOperations(schemaDirPath(root))
	if err != nil {
		testutil.FailErr(t, "load tools/schemas", err)
	}
	retirements, err := loadToolRetirements(defaultRetirementsPath(root))
	if err != nil {
		testutil.FailErr(t, "load agent-public-retirements.json", err)
	}
	cfg, err := Load(configFilePath(root))
	if err != nil {
		testutil.FailErr(t, "load tool-presentation.yaml", err)
	}
	return cfg, schemas, retirements
}

func TestBundledPresentationValidates(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	if err := cfg.Validate(schemas, retirements); err != nil {
		testutil.FailErr(t, "validate bundled tool-presentation.yaml", err)
	}
}

func TestBundledPresentationCoversEverySchemaTool(t *testing.T) {
	cfg, schemas, _ := loadBundled(t)
	if len(cfg.Tools) != len(schemas.Tools) {
		t.Fatalf("tool-presentation.yaml has %d tools, tools/schemas has %d — they must stay 1:1",
			len(cfg.Tools), len(schemas.Tools))
	}
}

func TestValidateRejectsUnknownTool(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	cfg.Tools["not_a_real_tool"] = Entry{}

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("expected an entry with no tools/schemas unit to fail validation")
	}
	if !strings.Contains(err.Error(), "not_a_real_tool") {
		t.Fatalf("error should name the unknown tool, got: %v", err)
	}
}

func TestValidateRejectsMissingEntry(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	delete(cfg.Tools, "read")

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("expected a schema tool with no presentation entry to fail validation")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Fatalf("error should name the uncovered tool, got: %v", err)
	}
}

func TestValidateRejectsTitleKeyThatIsNotAnArg(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	cfg.Tools["read"] = Entry{TitleKeys: []string{"nonexistent_arg"}}

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("expected a title key that is not a schema property to fail validation")
	}
	if !strings.Contains(err.Error(), "nonexistent_arg") {
		t.Fatalf("error should name the bad key, got: %v", err)
	}
}

func TestValidateRejectsRemovedCanonicalTitleKey(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)

	entry := schemas.Tools["grep"]
	props, _ := entry.Schema["properties"].(map[string]any)
	if _, ok := props["pattern"]; !ok {
		t.Fatal("fixture drift: grep declares no pattern property")
	}
	delete(props, "pattern")
	schemas.Tools["grep"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("expected a removed title key to fail validation")
	}
	if !strings.Contains(err.Error(), `tool "grep": title key "pattern"`) {
		t.Fatalf("error should name the removed grep title key, got: %v", err)
	}
}

func TestValidateRejectsUnknownKind(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["read"]
	entry.Kind = "reading"
	cfg.Tools["read"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("expected an unknown kind to fail validation")
	}
	if !strings.Contains(err.Error(), "reading") {
		t.Fatalf("error should name the bad kind, got: %v", err)
	}
}

func TestEveryActivityRoleHasATierAndEveryToolHasARole(t *testing.T) {
	for _, role := range ActivityRoles() {
		if role.Tier() <= 0 {
			t.Fatalf("role %q has no tier", role)
		}
	}
	cfg, _, _ := loadBundled(t)
	for name, entry := range cfg.Tools {
		if entry.Activity.Role == "" {
			t.Fatalf("tool %q declares no activity.role, so its span would rank as nothing", name)
		}
	}
}

func TestValidateRejectsUnknownActivityRole(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["read"]
	entry.Activity.Role = "reading"
	cfg.Tools["read"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("expected an unknown activity.role to fail validation")
	}
	if !strings.Contains(err.Error(), "reading") {
		t.Fatalf("error should name the bad activity.role, got: %v", err)
	}
}

func TestValidateRejectsPathEntryWithoutPathArg(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["git_commit"]
	entry.PathEntry = api.NavigationEntryKindFile
	cfg.Tools["git_commit"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil || !strings.Contains(err.Error(), "git_commit") {
		t.Fatalf("path_entry on a tool without a path arg validated: %v", err)
	}
}

func TestValidateRejectsUnknownPathEntry(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["read"]
	entry.PathEntry = "symlink"
	cfg.Tools["read"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("unknown path_entry validated: %v", err)
	}
}

func TestFileMutationToolsDeclareFilePathEntry(t *testing.T) {
	cfg, _, _ := loadBundled(t)
	entries := cfg.PathEntries()
	for _, name := range cfg.ToolsWithKind(KindWrite) {
		if entries[name] != api.NavigationEntryKindFile {
			t.Errorf("write-card tool %q path_entry = %q, want file", name, entries[name])
		}
	}
	if entries["list_dir"] != api.NavigationEntryKindFolder {
		t.Errorf("list_dir path_entry = %q, want folder", entries["list_dir"])
	}
}

func TestSurveyToolsStayGenericKind(t *testing.T) {
	cfg, _, _ := loadBundled(t)
	kinds := cfg.Kinds()

	for _, tool := range []string{"find", "list_dir", "stat", "wc", "jq", "task"} {
		if kind, ok := kinds[tool]; ok {
			t.Errorf("tool %q should render generically, got kind %q", tool, kind)
		}
	}
	for tool, want := range map[string]Kind{
		"read": KindRead, "grep": KindRead,
		"write": KindWrite, "edit": KindWrite,
		"command": KindCommand,
	} {
		if kinds[tool] != want {
			t.Errorf("tool %q kind = %q, want %q", tool, kinds[tool], want)
		}
	}
}

func TestValidateRejectsUnknownVisibility(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["read"]
	entry.Visibility = "sometimes"
	cfg.Tools["read"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("expected an unknown visibility class to fail validation")
	}
	if !strings.Contains(err.Error(), "sometimes") {
		t.Fatalf("error should name the bad visibility, got: %v", err)
	}
}

func TestVisibilityClassMembership(t *testing.T) {
	cfg, _, _ := loadBundled(t)

	for _, tc := range []struct {
		vis  Visibility
		want []string
	}{
		{VisibilityCoordinatorInternal, []string{"git_status", "pack_board", "read_findings", "read_review", "update_progress"}},
		{VisibilityLongRunning, []string{"command", "instruct_worker", "python", "summarize", "survey_repo", "task", "wait"}},
	} {
		got := cfg.ToolsWithVisibility(tc.vis)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("visibility %s = %v, want %v", tc.vis, got, tc.want)
		}
	}
}

func TestUnsetVisibilityIsDefault(t *testing.T) {
	cfg, _, _ := loadBundled(t)

	named := map[string]bool{}
	for _, vis := range []Visibility{
		VisibilityCoordinatorInternal, VisibilityLongRunning,
	} {
		for _, tool := range cfg.ToolsWithVisibility(vis) {
			named[tool] = true
		}
	}
	for _, tool := range cfg.ToolsWithVisibility(VisibilityDefault) {
		if named[tool] {
			t.Errorf("tool %q is in both the default and a named visibility class", tool)
		}
		if cfg.Tools[tool].Visibility != "" {
			t.Errorf("tool %q has explicit visibility but landed in default", tool)
		}
	}
}

func TestValidateRejectsTitleKeyThatCannotProduceAString(t *testing.T) {
	cases := []struct {
		name     string
		tool     string
		key      string
		contains string
	}{
		{"object", "submit_verdict", "verdict", "an object"},
		{"integer", "wait", "timeout_ms", "an integer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, schemas, retirements := loadBundled(t)
			entry := cfg.Tools[tc.tool]
			entry.TitleKeys = []string{tc.key}
			cfg.Tools[tc.tool] = entry

			err := cfg.Validate(schemas, retirements)
			if err == nil {
				t.Fatalf("title key %q on %q should fail validation", tc.key, tc.tool)
			}
			if !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error should name the key and its type (%q), got: %v", tc.contains, err)
			}
		})
	}
}

func TestValidateRejectsClosedEnumTitleKey(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["render_view"]
	entry.TitleKeys = []string{"mime"}
	cfg.Tools["render_view"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("a closed-enum title key should fail validation")
	}
	if !strings.Contains(err.Error(), "closed enum") {
		t.Fatalf("error should say the key is a closed enum, got: %v", err)
	}
}

func TestValidateAcceptsPrintableTitleKeyShapes(t *testing.T) {
	for _, tc := range []struct{ tool, key string }{
		{"copy", "copies"},             // array of {from,to}
		{"update_progress", "replace"}, // array of {label}
		{"update_progress", "update"},  // array of {id}
		{"stat", "paths"},              // array of strings
		{"read", "path"},               // plain string
	} {
		cfg, schemas, retirements := loadBundled(t)
		entry := cfg.Tools[tc.tool]
		entry.TitleKeys = []string{tc.key}
		cfg.Tools[tc.tool] = entry

		if err := cfg.Validate(schemas, retirements); err != nil {
			t.Fatalf("title key %q on %q must stay legal: %v", tc.key, tc.tool, err)
		}
	}
}

func TestEveryToolDeclaresActivityPresentation(t *testing.T) {
	cfg, _, _ := loadBundled(t)
	for name, entry := range cfg.Tools {
		if entry.Activity.Headline == "" || entry.Activity.Salience == "" {
			t.Errorf("tool %q declares incomplete activity presentation", name)
		}
	}
}

func TestValidateRejectsMissingActivityHeadline(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["read"]
	entry.Activity.Headline = ""
	cfg.Tools["read"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("a tool with no activity headline should fail validation")
	}
	if !strings.Contains(err.Error(), `tool "read": activity.headline is required`) {
		t.Fatalf("error should name the tool, got: %v", err)
	}
}

func TestValidateRejectsUnknownActivitySalience(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["read"]
	entry.Activity.Salience = "loud"
	cfg.Tools["read"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("an unknown activity salience should fail validation")
	}
	if !strings.Contains(err.Error(), `unknown activity.salience "loud"`) {
		t.Fatalf("error should name the bad salience, got: %v", err)
	}
}

func TestValidateRejectsActivityHeadlineWhitespace(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["read"]
	entry.Activity.Headline = " investigating "
	cfg.Tools["read"] = entry

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("an activity headline with surrounding whitespace should fail validation")
	}
	if !strings.Contains(err.Error(), "has surrounding whitespace") {
		t.Fatalf("error should explain the whitespace, got: %v", err)
	}
}

func TestActivityPresentationWeights(t *testing.T) {
	cfg, _, _ := loadBundled(t)
	activities := cfg.ActivityPresentations()

	for tool, want := range map[string]struct {
		headline string
		weight   int
	}{
		"update_progress": {headline: "coordinating", weight: 0},
		"read":            {headline: "reading files", weight: 1},
		"command":         {headline: "running commands", weight: 3},
		"edit":            {headline: "editing files", weight: 6},
	} {
		activity := activities[tool]
		if activity.Headline != want.headline || activity.Weight() != want.weight {
			t.Errorf("activity for %q = %+v (weight %d), want %+v", tool, activity, activity.Weight(), want)
		}
	}
	if len(activities) != len(cfg.Tools)+len(cfg.RetiredTools) {
		t.Errorf("activity presentations cover %d tools, want %d", len(activities), len(cfg.Tools)+len(cfg.RetiredTools))
	}
}

func TestLoadRejectsUnknownEntryField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tool-presentation.yaml")
	body := "fallback_title_keys: [path]\ntools:\n  read:\n    run_label: \"Reading…\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		testutil.FailErr(t, "write fixture", err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("a misspelled entry field should fail Load, not be dropped")
	}
}

func TestValidateRequiresLabelsForEveryTool(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	read := cfg.Tools["read"]
	read.Label = ""
	cfg.Tools["read"] = read
	task := cfg.Tools["task"]
	task.Label = ""
	cfg.Tools["task"] = task

	err := cfg.Validate(schemas, retirements)
	if err == nil {
		t.Fatal("expected missing labels to fail validation")
	}
	for _, want := range []string{`tool "read": label is required`, `tool "task": label is required`} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should contain %q, got: %v", want, err)
		}
	}
}

func TestValidateRetirementsAndNewProperties(t *testing.T) {
	t.Run("retired successors exclude live tools and resolve absent tools to first successor", func(t *testing.T) {
		cfg, _, retirements := loadBundled(t)
		successors := cfg.RetiredSuccessors(retirements)
		for name, retirement := range retirements {
			_, live := cfg.Tools[name]
			got, mapped := successors[name]
			switch {
			case live:
				if mapped {
					t.Errorf("live tool %q should keep its own entry, not map to %q", name, got)
				}
			case len(retirement.Successors) > 0:
				if !mapped || got != retirement.Successors[0] {
					t.Errorf("retired tool %q mapped to %q (ok=%v), want %q", name, got, mapped, retirement.Successors[0])
				}
			default:
				if mapped {
					t.Errorf("successor-less retired tool %q should not map in RetiredSuccessors, got %q", name, got)
				}
				if _, declared := cfg.RetiredTools[name]; !declared {
					t.Errorf("successor-less retired tool %q missing from retired_tools", name)
				}
			}
		}
	})

	t.Run("a retired tool's own entry wins over its successor", func(t *testing.T) {
		cfg, schemas, retirements := loadBundled(t)
		const name = "delegate_dispatch"
		if cfg.RetiredSuccessors(retirements)[name] == "" {
			t.Fatalf("control: %q is not presented as a successor", name)
		}
		cfg.RetiredTools[name] = cfg.RetiredTools["surface_note"]
		if err := cfg.Validate(schemas, retirements); err != nil {
			testutil.FailErr(t, "cfg.Validate failed", err)
		}
		if successor, mapped := cfg.RetiredSuccessors(retirements)[name]; mapped {
			t.Errorf("%q keeps its own entry but is presented as %q", name, successor)
		}
		entry := cfg.RetiredTools[name]
		entry.Label = ""
		cfg.RetiredTools[name] = entry
		if err := cfg.Validate(schemas, retirements); err == nil {
			t.Error("an entry without a label was accepted")
		}
	})

	t.Run("rejects missing retired_tools entry for successor-less retired tool", func(t *testing.T) {
		cfg, schemas, retirements := loadBundled(t)
		delete(cfg.RetiredTools, "surface_note")
		if err := cfg.Validate(schemas, retirements); err == nil || !strings.Contains(err.Error(), "surface_note") {
			t.Fatalf("expected missing retired_tools entry to fail validation, got: %v", err)
		}
	})

	t.Run("rejects retired_tools entry for live or unknown tool", func(t *testing.T) {
		for name, key := range map[string]string{
			"live tool":   "read",
			"not retired": "not_a_retired_tool",
		} {
			t.Run(name, func(t *testing.T) {
				cfg, schemas, retirements := loadBundled(t)
				cfg.RetiredTools[key] = cfg.RetiredTools["surface_note"]
				if err := cfg.Validate(schemas, retirements); err == nil || !strings.Contains(err.Error(), "retired_tools") {
					t.Fatalf("Validate with retired_tools[%q] = %v, want error", key, err)
				}
			})
		}
	})

	t.Run("rejects invalid program_activity, watch_role, and title_format", func(t *testing.T) {
		cfg, schemas, retirements := loadBundled(t)
		cmd := cfg.Tools["command"]
		cmd.ProgramActivity = "invalid"
		cmd.WatchRole = "invalid"
		cmd.TitleFormat = "invalid"
		cfg.Tools["command"] = cmd
		err := cfg.Validate(schemas, retirements)
		if err == nil {
			t.Fatal("expected invalid property values to fail validation")
		}
		for _, want := range []string{"program_activity", "watch_role", "title_format"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error should mention %q, got: %v", want, err)
			}
		}
	})

	t.Run("rejects pair title_format with fewer than 2 title_keys", func(t *testing.T) {
		cfg, schemas, retirements := loadBundled(t)
		entry := cfg.Tools["read"]
		entry.TitleFormat = TitleFormatPair
		entry.TitleKeys = []string{"path"}
		cfg.Tools["read"] = entry
		if err := cfg.Validate(schemas, retirements); err == nil || !strings.Contains(err.Error(), "at least 2 title_keys") {
			t.Fatalf("expected pair title_format validation failure, got: %v", err)
		}
	})
}

func TestWaitPresentationCoversExactlyTheSchemaInPriorityOrder(t *testing.T) {
	cfg, schemas, _ := loadBundled(t)
	kinds := toolschema.ConditionKindEnum(schemas.Tools["wait"].Schema)
	if len(kinds) == 0 || len(cfg.WaitConditions) != len(kinds) {
		t.Fatalf("wait conditions: %v, presentation: %v", kinds, cfg.WaitConditions)
	}
	for i, row := range cfg.WaitConditions {
		rest := append([]waitCondition(nil), cfg.WaitConditions[:i]...)
		rest = append(rest, cfg.WaitConditions[i+1:]...)
		rest = rest[:len(rest):len(rest)]
		for _, invalid := range [][]waitCondition{
			rest,
			append(rest, waitCondition{Kind: row.Kind}),
			append(rest, waitCondition{Kind: "unknown", Label: row.Label}),
			append(append(rest, row), row),
		} {
			if err := validateWaitConditions(invalid, kinds); err == nil {
				t.Fatalf("accepted incomplete or ambiguous presentation for %s", row.Kind)
			}
		}
	}
}

func TestLoadToolRetirements_RejectsDuplicateKeysAndAllowsSharedSuccessor(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name    string
		body    string
		wantKey string
	}{
		{
			name:    "duplicate_tool_key",
			body:    `{"vocabularies":{"tools":{"delegate_dispatch":["read"],"\u0064elegate_dispatch":["task"]}}}`,
			wantKey: "delegate_dispatch",
		},
		{
			name:    "duplicate_vocabularies_key",
			body:    `{"vocabularies":{"tools":{"delegate_dispatch":["read"]}},"vocabularies":{"tools":{"delegate_status":["pack_board"]}}}`,
			wantKey: "vocabularies",
		},
		{
			name:    "duplicate_tools_key",
			body:    `{"vocabularies":{"tools":{"delegate_dispatch":["read"]},"tools":{"delegate_status":["pack_board"]}}}`,
			wantKey: "tools",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dupPath := filepath.Join(dir, tc.name+".json")
			if err := os.WriteFile(dupPath, []byte(tc.body), 0o600); err != nil {
				t.Fatalf("write dup retirements: %v", err)
			}
			if _, err := loadToolRetirements(dupPath); err == nil || !strings.Contains(err.Error(), tc.wantKey) {
				t.Fatalf("expected duplicate key error mentioning %q, got %v", tc.wantKey, err)
			}
		})
	}

	okPath := filepath.Join(dir, "ok.json")
	okBody := `{"vocabularies":{"tools":{"delegate_status":["pack_board"],"handoff_health":["pack_board"]}}}`
	if err := os.WriteFile(okPath, []byte(okBody), 0o600); err != nil {
		t.Fatalf("write valid retirements: %v", err)
	}
	got, err := loadToolRetirements(okPath)
	if err != nil {
		t.Fatalf("loadToolRetirements unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 entries sharing successor, got %d", len(got))
	}
}

func TestValidateWorkerDispatchTools_RejectsInvalidAndDuplicateNames(t *testing.T) {
	cfg, _, _ := loadBundled(t)
	got, err := cfg.ValidateWorkerDispatchTools([]string{"task"})
	if err != nil || len(got) != 1 || got[0] != "task" {
		t.Fatalf("ValidateWorkerDispatchTools([task]) = (%v, %v), want ([task], nil)", got, err)
	}
	for name, raw := range map[string][]string{
		"empty":      nil,
		"blank":      {" "},
		"whitespace": {" task "},
		"duplicate":  {"task", "task"},
		"unknown":    {"no_such_tool"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := cfg.ValidateWorkerDispatchTools(raw); err == nil {
				t.Fatalf("ValidateWorkerDispatchTools(%v) unexpectedly succeeded", raw)
			}
		})
	}
}
