package nativemanifest_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBundledApprovalReversibilityExhaustive(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)
	if err := cfg.ValidateApprovalReversibility(); err != nil {
		t.Fatalf("ValidateApprovalReversibility: %v", err)
	}
	rev, rec, irr := cfg.ToolsByTier()
	if len(rev) == 0 || len(rec) == 0 {
		t.Fatalf("expected non-empty reversible/recoverable sets; got rev=%d rec=%d irr=%d", len(rev), len(rec), len(irr))
	}
	if len(irr) != 1 || irr[0] != "secret_revoke" {
		t.Fatalf("irreversible tools = %v, want [secret_revoke]", irr)
	}
}

func TestBundledToolContractsAreClosed(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)
	if err := cfg.ValidateToolContracts(); err != nil {
		t.Fatalf("ValidateToolContracts: %v", err)
	}
	if cfg.TurnOrder["wait"] != nativemanifest.TurnOrderTerminal {
		t.Fatalf("turn_order = %+v", cfg.TurnOrder)
	}
	for _, retired := range []string{"summarize", "survey_repo"} {
		if cfg.HasTool(retired) {
			t.Fatalf("retired tool %q still declared in native manifest", retired)
		}
		if got := cfg.TurnOrder[retired]; got != "" {
			t.Fatalf("retired tool %q turn_order = %q, want absent", retired, got)
		}
		if got := cfg.BatchConcurrencyLimit[retired]; got != 0 {
			t.Fatalf("retired tool %q batch_concurrency_limit = %d, want absent", retired, got)
		}
	}
	for _, tool := range []string{"fetch_url", "web_search"} {
		if cfg.BatchPolicy[tool] != nativemanifest.BatchSameTool || cfg.BatchOptInArg[tool] != "parallel" || cfg.BatchConcurrencyLimit[tool] != 4 {
			t.Fatalf("%s batch contract = policy %q opt-in %q cap %d", tool, cfg.BatchPolicy[tool], cfg.BatchOptInArg[tool], cfg.BatchConcurrencyLimit[tool])
		}
	}
	if got := cfg.BatchSerialWhenArg["fetch_url"]; got != "" {
		t.Fatalf("fetch_url batch_serial_when_arg = %q want no write condition", got)
	}
}

func TestValidateToolContractsRejectsIncompleteOptInBatch(t *testing.T) {
	cfg := nativemanifest.Config{
		ApprovalReversibility: map[string]string{"fetch_url": nativemanifest.TierRecoverable},
		Owner:                 map[string]string{"fetch_url": "web_research"},
		BatchPolicy:           map[string]string{"fetch_url": nativemanifest.BatchSameTool},
		BatchOptInArg:         map[string]string{"fetch_url": "parallel"},
		Lifecycle:             map[string]string{"fetch_url": nativemanifest.LifecycleEffectAttempt},
		Families:              map[string][]string{"web": {"fetch_url"}},
	}
	if err := cfg.ValidateToolContracts(); err == nil || !strings.Contains(err.Error(), "missing batch_concurrency_limit") {
		t.Fatalf("ValidateToolContracts error = %v", err)
	}
}

func TestBundledGrantTargetScopesValid(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)

	known := func(tool string) bool {
		if cfg.HasTool(tool) {
			return true
		}
		_, ok := cfg.Reversibility(tool)
		return ok
	}
	if err := cfg.ValidateGrantTargetScopes(known); err != nil {
		t.Fatalf("ValidateGrantTargetScopes: %v", err)
	}
	if got := cfg.PathScopedTools(); len(got) == 0 {
		t.Fatal("expected at least one path-scoped tool")
	}
	if got := cfg.CommandScopedTools(); len(got) == 0 {
		t.Fatal("expected at least one command-scoped tool")
	}
}

func TestValidateGrantTargetScopesRejectsUnknownValue(t *testing.T) {
	cfg := nativemanifest.Config{
		GrantTargetScope: map[string]string{"write": "everywhere"},
	}
	err := cfg.ValidateGrantTargetScopes(func(string) bool { return true })
	if err == nil {
		t.Fatal("expected an unknown grant_target_scope value to be rejected")
	}
}

func TestValidateGrantTargetScopesRejectsUnknownTool(t *testing.T) {
	cfg := nativemanifest.Config{
		GrantTargetScope: map[string]string{"wrote": "path"},
	}
	err := cfg.ValidateGrantTargetScopes(func(string) bool { return false })
	if err == nil {
		t.Fatal("expected a grant_target_scope key naming no known tool to be rejected")
	}
}

func TestBundledProcessSpawningToolsValid(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)
	known := func(tool string) bool {
		if cfg.HasTool(tool) {
			return true
		}
		_, ok := cfg.Reversibility(tool)
		return ok
	}
	if err := cfg.ValidateSpawnsProcess(known); err != nil {
		t.Fatalf("ValidateSpawnsProcess: %v", err)
	}
	got := cfg.ProcessSpawningTools()
	want := map[string]bool{
		"command": true, "verify": true, "terminal_open": true, "scan_pack": true,
		"capture_page": true, "measure_page": true, "render_view": true, "page_open": true,
	}
	for _, tool := range got {
		delete(want, tool)
	}
	if len(want) != 0 {
		t.Fatalf("bundled spawns_process missing tools: %v", want)
	}
}

func TestValidateSpawnsProcessRejectsDuplicateAndUnknown(t *testing.T) {
	cfg := nativemanifest.Config{SpawnsProcess: []string{"command", "command", "missing"}}
	if err := cfg.ValidateSpawnsProcess(func(tool string) bool { return tool == "command" }); err == nil {
		t.Fatal("expected duplicate and unknown process tools to be rejected")
	}
}

func TestBundledMultiRootIsClosed(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)
	known := func(tool string) bool {
		if cfg.HasTool(tool) {
			return true
		}
		_, ok := cfg.Reversibility(tool)
		return ok
	}
	if err := cfg.ValidateMultiRoot(known); err != nil {
		t.Fatalf("ValidateMultiRoot: %v", err)
	}
	tools := cfg.MultiRootTools()
	if len(tools) == 0 {
		t.Fatal("multi_root classified no tools")
	}
	for _, capability := range nativemanifest.MultiRootCapabilities() {
		found := false
		for _, assigned := range tools {
			if assigned == capability {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no tool is classified %q — an unused capability is one nobody meant", capability)
		}
	}
}

// Every tool belongs to exactly one compiled bucket.
func TestMultiRootRejectsAnUnclassifiedNativeTool(t *testing.T) {
	cfg := nativemanifest.Config{
		Native:    map[string][]string{"filesystem": {"read", "write"}},
		MultiRoot: map[string][]string{"path": {"write"}},
	}
	err := cfg.ValidateMultiRoot(func(string) bool { return true })
	if err == nil {
		t.Fatal("want an error for a native tool missing from multi_root")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Fatalf("error should name the tool: %v", err)
	}
}

func TestMultiRootRejectsAToolClassifiedTwice(t *testing.T) {
	cfg := nativemanifest.Config{MultiRoot: map[string][]string{
		"path": {"read"},
		"none": {"read"},
	}}
	err := cfg.ValidateMultiRoot(func(string) bool { return true })
	if err == nil {
		t.Fatal("want an error for a tool classified twice")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Fatalf("error should name the tool: %v", err)
	}
}

func TestMultiRootRejectsAnUnknownCapability(t *testing.T) {
	cfg := nativemanifest.Config{MultiRoot: map[string][]string{"sideways": {"read"}}}
	err := cfg.ValidateMultiRoot(func(string) bool { return true })
	if err == nil {
		t.Fatal("want an error for an unknown capability id")
	}
	if !strings.Contains(err.Error(), "sideways") {
		t.Fatalf("error should name the capability: %v", err)
	}
}

func TestMultiRootRejectsAnUnknownTool(t *testing.T) {
	cfg := nativemanifest.Config{MultiRoot: map[string][]string{"path": {"no_such_tool"}}}
	err := cfg.ValidateMultiRoot(func(string) bool { return false })
	if err == nil {
		t.Fatal("want an error for an unknown tool")
	}
	if !strings.Contains(err.Error(), "no_such_tool") {
		t.Fatalf("error should name the tool: %v", err)
	}
}

// Command activity is one manifest's declaration: a second one is refused.
func TestCommandActivityIsDeclaredByOneManifest(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)
	if len(cfg.CommandActivity.Operations) == 0 || len(cfg.CommandActivity.Defaults) == 0 {
		t.Fatalf("bundled manifests declare no command activity: %+v", cfg.CommandActivity)
	}
	if err := cfg.Absorb(nativemanifest.Config{CommandActivity: cfg.CommandActivity}); err == nil {
		t.Fatal("command activity declared in two manifests was merged")
	}
}

func TestToolPropertiesValidation(t *testing.T) {
	known := func(tool string) bool {
		return tool == "read" || tool == "terminal_send" || tool == "python" || tool == "verify"
	}
	valid := nativemanifest.Config{
		Properties: nativemanifest.ToolProperties{
			PaginatedArguments:   map[string][]string{"read": {"offset", "limit"}},
			KeystrokeArg:         map[string]string{"terminal_send": "input"},
			DisplayOnlyArgs:      map[string][]string{"python": {"purpose"}},
			ProgramResultVersion: map[string]int{"verify": 2},
		},
	}
	if err := valid.ValidatePaginatedArguments(known); err != nil {
		t.Fatalf("valid paginated_arguments failed: %v", err)
	}
	if err := valid.ValidateKeystrokeArg(known); err != nil {
		t.Fatalf("valid keystroke_arg failed: %v", err)
	}
	if err := valid.ValidateDisplayOnlyArgs(known); err != nil {
		t.Fatalf("valid display_only_args failed: %v", err)
	}
	if err := valid.ValidateProgramResultVersion(known); err != nil {
		t.Fatalf("valid program_result_version failed: %v", err)
	}

	cases := []struct {
		name string
		err  error
		want string
	}{
		{"paginated unknown tool", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{PaginatedArguments: map[string][]string{"unknown": {"offset"}}}}).ValidatePaginatedArguments(known), "unknown tool"},
		{"paginated empty list", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{PaginatedArguments: map[string][]string{"read": {}}}}).ValidatePaginatedArguments(known), "requires at least one argument"},
		{"paginated empty arg", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{PaginatedArguments: map[string][]string{"read": {" "}}}}).ValidatePaginatedArguments(known), "empty argument name"},
		{"paginated dup arg", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{PaginatedArguments: map[string][]string{"read": {"offset", "offset"}}}}).ValidatePaginatedArguments(known), "duplicate argument"},
		{"keystroke unknown tool", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{KeystrokeArg: map[string]string{"unknown": "input"}}}).ValidateKeystrokeArg(known), "unknown tool"},
		{"keystroke empty arg", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{KeystrokeArg: map[string]string{"terminal_send": " "}}}).ValidateKeystrokeArg(known), "empty argument name"},
		{"display unknown tool", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{DisplayOnlyArgs: map[string][]string{"unknown": {"purpose"}}}}).ValidateDisplayOnlyArgs(known), "unknown tool"},
		{"version unknown tool", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{ProgramResultVersion: map[string]int{"unknown": 2}}}).ValidateProgramResultVersion(known), "unknown tool"},
		{"version non-positive", (nativemanifest.Config{Properties: nativemanifest.ToolProperties{ProgramResultVersion: map[string]int{"verify": 0}}}).ValidateProgramResultVersion(known), "must be positive"},
	}
	for _, tc := range cases {
		if tc.err == nil || !strings.Contains(tc.err.Error(), tc.want) {
			t.Errorf("%s: got %v, want substring %q", tc.name, tc.err, tc.want)
		}
	}
}

func TestActivityEntryValidatesPresentation(t *testing.T) {
	base := nativemanifest.ActivityEntry{
		When:  nativemanifest.ActivityAlways,
		Group: "Reading files",
		Label: "Read file",
		Phase: api.CommandActivityPhaseInspect,
	}
	for _, phase := range api.AllCommandActivityPhaseValues() {
		for _, tier := range []int{0, 1, 2} {
			entry := base
			entry.Phase = phase
			entry.HeadlineTier = tier
			testutil.FailErr(t, "valid phase and headline_tier", entry.Validate())
		}
	}
	for _, phase := range []api.CommandActivityPhase{"", "unknown_phase"} {
		entry := base
		entry.Phase = phase
		if err := entry.Validate(); err == nil {
			t.Fatalf("activity phase %q should be rejected", phase)
		}
	}
	invalid := base
	invalid.Subject = "unknown_subject"
	if err := invalid.Validate(); err == nil {
		t.Fatal("accepted undeclared activity subject")
	}
	for _, tier := range []int{-1, 3} {
		entry := base
		entry.HeadlineTier = tier
		if err := entry.Validate(); err == nil {
			t.Fatalf("headline_tier %d should be rejected", tier)
		}
	}
}

// Every activity entry is presentable, and a retired form is never one a
// caller can still run.
func TestCommandActivityRefusesWhatItCannotPresent(t *testing.T) {
	bundled, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)
	known := func(operation string) bool { return operation == "live_operation" }
	entry := bundled.CommandActivity.Defaults[nativemanifest.ActivityDefaultRead]
	good, bad := []nativemanifest.ActivityEntry{entry}, []nativemanifest.ActivityEntry{{Group: "Reading files"}}
	defaults := func(change func(map[string]nativemanifest.ActivityEntry)) nativemanifest.CommandActivity {
		out := maps.Clone(bundled.CommandActivity.Defaults)
		change(out)
		return nativemanifest.CommandActivity{Defaults: out}
	}
	with := func(change func(*nativemanifest.CommandActivity)) nativemanifest.CommandActivity {
		out := defaults(func(map[string]nativemanifest.ActivityEntry) {})
		change(&out)
		return out
	}
	retired := func(operation string, entries []nativemanifest.ActivityEntry) nativemanifest.CommandActivity {
		return with(func(a *nativemanifest.CommandActivity) {
			a.Retired.Operations = map[string]nativemanifest.RetiredOperationActivity{operation: {Entries: entries}}
		})
	}
	command := func(entries []nativemanifest.ActivityEntry) nativemanifest.CommandActivity {
		return with(func(a *nativemanifest.CommandActivity) {
			a.Retired.Commands = map[string][]nativemanifest.ActivityEntry{"old-command": entries}
		})
	}
	operation := func(name string, entries []nativemanifest.ActivityEntry) nativemanifest.CommandActivity {
		return with(func(a *nativemanifest.CommandActivity) {
			a.Operations = map[string][]nativemanifest.ActivityEntry{name: entries}
		})
	}
	for name, tc := range map[string]struct {
		activity nativemanifest.CommandActivity
		accepted bool
	}{
		"live operation":            {operation("live_operation", good), true},
		"unknown operation":         {operation("missing_operation", good), false},
		"operation without entries": {operation("live_operation", nil), false},
		"operation with bad entry":  {operation("live_operation", bad), false},
		"retired operation":         {retired("old_operation", good), true},
		"retired but live":          {retired("live_operation", good), false},
		"retired without entries":   {retired("old_operation", nil), false},
		"retired command":           {command(good), true},
		"retired command bad entry": {command(bad), false},
		"missing default": {defaults(func(m map[string]nativemanifest.ActivityEntry) {
			delete(m, nativemanifest.ActivityDefaultRun)
		}), false},
		"bad default": {defaults(func(m map[string]nativemanifest.ActivityEntry) {
			m[nativemanifest.ActivityDefaultRun] = bad[0]
		}), false},
		"unknown default": {defaults(func(m map[string]nativemanifest.ActivityEntry) { m["other"] = entry }), false},
	} {
		err := nativemanifest.Config{CommandActivity: tc.activity}.ValidateCommandActivity(known)
		if (err == nil) != tc.accepted {
			t.Errorf("%s: accepted=%t, want %t (%v)", name, err == nil, tc.accepted, err)
		}
	}
}
