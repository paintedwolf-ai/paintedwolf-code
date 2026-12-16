package invocation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type testActivityGroup struct {
	name         string
	headlineTier int
}

var (
	groupCheckingFileMetadata  = testActivityGroup{name: "Checking file metadata", headlineTier: 0}
	groupComparingFiles        = testActivityGroup{name: "Comparing files", headlineTier: 1}
	groupInspectingEnvironment = testActivityGroup{name: "Inspecting environment", headlineTier: 0}
	groupInspectingGit         = testActivityGroup{name: "Inspecting Git", headlineTier: 1}
	groupManagingGitBranches   = testActivityGroup{name: "Managing Git branches", headlineTier: 0}
	groupMappingCodebase       = testActivityGroup{name: "Mapping codebase", headlineTier: 2}
	groupReadingFiles          = testActivityGroup{name: "Reading files", headlineTier: 1}
	groupRecordingGitChanges   = testActivityGroup{name: "Recording Git changes", headlineTier: 1}
	groupSearchingCodebase     = testActivityGroup{name: "Searching codebase", headlineTier: 1}
	groupSummarizingSource     = testActivityGroup{name: "Summarizing source", headlineTier: 2}
	groupSyncingGitRemote      = testActivityGroup{name: "Syncing Git remote", headlineTier: 0}
)

func makeActivityRule(role string, group testActivityGroup, label string, phase api.CommandActivityPhase) activityRule {
	return activityRule{role: role, group: group.name, headlineTier: group.headlineTier, label: label, phase: phase}
}

func activityFixture(id, parent, operation, command string, start int) activityInput {
	zero := 0
	return activityInput{operation: operation, pipeline: parent != "root", arguments: map[string]any{}, receipt: api.CommandExecutionReceipt{ID: id, NodeID: id, ParentExecutionID: parent, NativeCommand: command, Command: command, Owner: fixtureOwner(operation, command), State: "completed", StatusCode: &zero, Lifecycle: "read_only", EffectClasses: []string{"read_only"}}, span: api.CommandActivitySpan{SourceRef: "source", StartByte: start, EndByte: start + 3}}
}

// fixtureOwner is the manifest owner a native tool execution without a
// catalog command records.
func fixtureOwner(operation, command string) string {
	if command != "" {
		return ""
	}
	manifest, err := nativemanifest.Load()
	if err != nil {
		panic(err)
	}
	return manifest.Owner[operation]
}

func activityGroups(inputs ...activityInput) []activityGroup {
	var groups []activityGroup
	for i, input := range inputs {
		groups = append(groups, activityGroup{input: input, key: activityKey{node: input.receipt.ID}, parent: activityKey{node: input.receipt.ParentExecutionID}, ordinal: int64(i + 1), counts: activityCounts{total: 1}})
	}
	return groups
}

func TestActivityStructureFoldsPipelineRegardlessOfStartOrder(t *testing.T) {
	pipe := activityFixture("pipe", "root", "program |", "", 0)
	head := activityFixture("head", "pipe", "read", "head", 20)
	process := activityFixture("process", "pipe", "command", "external", 0)
	process.arguments["command"] = "scc src"
	groups := activityGroups(pipe, head, process)
	before := composeActivityGroups(groups[:2], activityProgramRunning)
	after := composeActivityGroups(groups, activityProgramRunning)
	if len(before) != 0 || len(after) != 1 || after[0].ID != "process" || after[0].ExecutionCount != 2 || after[0].Subject != "scc src" || after[0].Phase != "execute" {
		t.Fatalf("pipeline activities: before=%+v after=%+v", before, after)
	}
	if got := composeActivityGroups(groups, activityProgramSettled); got[0].ID != after[0].ID {
		t.Fatal("settlement moved the row")
	}
}

func TestActivityStructureCollapsesFindChildrenAndPreservesConsequences(t *testing.T) {
	find := activityFixture("find", "root", "find", "find", 0)
	dirname := activityFixture("dirname", "find", "dirname", "dirname", 0)
	write := activityFixture("write", "find", "write", "write", 0)
	write.receipt.EffectClasses = []string{"mutation"}
	groups := activityGroups(find, dirname, write)
	groups[1].counts.total = 10705
	activities := composeActivityGroups(groups, activityProgramSettled)
	if len(activities) != 2 || activities[0].ExecutionCount != 10706 || len(activities[0].ExecutionIDs) != 2 || activities[0].Phase != "inspect" || activities[1].Label != "Write file" || activities[1].Phase != "mutate" {
		t.Fatalf("effects and repetition: %+v", activities)
	}
}

func TestActivityCountsRollSupportingFailuresIntoTheRow(t *testing.T) {
	pipe := activityFixture("pipe", "root", "program |", "", 0)
	process := activityFixture("process", "pipe", "command", "external", 0)
	sort := activityFixture("sort", "pipe", "sort", "sort -rn", 20)
	groups := activityGroups(pipe, process, sort)
	groups[1].counts.total = 318
	groups[2].counts.failed = 1
	groups[2].input.receipt.State = "failed"
	activities := composeActivityGroups(groups, activityProgramSettled)
	if len(activities) != 1 || activities[0].State != "failed" || activities[0].FailedCount != 1 || activities[0].Repetitions != 318 || !strings.Contains(activities[0].Outcome, "reported failure") {
		t.Fatalf("outcomes: %+v", activities)
	}
	if activities[0].Steps[0].Outcome != "Exited 0" || activities[0].Steps[1].State != "failed" {
		t.Fatalf("step outcomes: %+v", activities[0].Steps)
	}
	groups[1].counts.running = 1
	if got := composeActivityGroups(groups, activityProgramRunning)[0]; got.State != "running" || got.ID != activities[0].ID {
		t.Fatalf("live repetition: %+v", got)
	}
}

func TestRecordingPhaseFoldsAndRollsRefusal(t *testing.T) {
	stage := activityFixture("stage", "root", "git_add", "git add", 0)
	stage.receipt.Lifecycle = "effect_attempt"
	stage.receipt.EffectClasses = nil
	commit := activityFixture("commit", "root", "git_commit", "git commit", 5)
	commit.receipt.Lifecycle = "effect_attempt"
	commit.receipt.EffectClasses = nil
	cd := activityFixture("cd", "root", "cd", "cd", 10)
	groups := activityGroups(stage, commit, cd)
	groups[1].counts.refused = 1
	groups[1].input.receipt.State = "refused"
	groups[2].counts.failed = 1
	groups[2].input.receipt.State = "failed"
	values := composeActivityGroups(groups, activityProgramSettled)
	if len(values) != 2 || values[0].Group != "Recording Git changes" || values[0].State != "refused" || values[0].FailedCount != 1 || len(values[0].Steps) != 2 {
		t.Fatalf("recording fold: %+v", values)
	}
	if values[0].Steps[1].State != "refused" || values[0].Steps[1].Outcome != "Refused" {
		t.Fatalf("refusal facts: %+v", values[0].Steps[1])
	}
	if values[1].State != "failed" {
		t.Fatalf("standalone failure: %+v", values[1])
	}
	live := composeActivityGroups(groups[:2], activityProgramRunning)
	if len(live) != 1 || live[0].ID != values[0].ID {
		t.Fatalf("settlement moved the row: %+v", live)
	}
}

func TestActivitiesUsePathsAndCatalogFacts(t *testing.T) {
	read := activityFixture("read", "root", "sed", "sed", 0)
	read.arguments["path_targets"] = map[string]any{"read": []any{"file.rs"}}
	external := activityFixture("external", "root", "command", "external", 10)
	external.arguments["command"] = "custom-helper claim-tests-passed"
	values := composeActivityGroups(activityGroups(read, external), activityProgramSettled)
	if len(values) != 2 || values[0].Label != "Read file" || values[0].Subject != "file.rs" || values[0].Phase != "inspect" || values[1].Label != "Run process" || values[1].Phase != "execute" {
		t.Fatalf("classification: %+v", values)
	}
}

func TestActivitiesRetainControlOnlyAndUnknownOperations(t *testing.T) {
	control := activityFixture("cd", "root", "cd", "cd", 0)
	if values := composeActivityGroups(activityGroups(control), activityProgramSettled); len(values) != 1 {
		t.Fatal("control-only execution disappeared")
	}
	if values := composeActivityGroups(activityGroups(control), activityProgramRunning); len(values) != 0 {
		t.Fatal("context became provisional work")
	}
	unknown := activityFixture("unknown", "root", "extension", "extension", 0)
	unknown.receipt.Lifecycle = "effect_attempt"
	unknown.receipt.EffectClasses = nil
	if got := composeActivityGroups(activityGroups(unknown), activityProgramSettled)[0]; got.Label != "Run command" {
		t.Fatalf("unknown operation: %+v", got)
	}
	for _, state := range []string{"prepared", "waiting", "refused", "failed", "interrupted", "unknown"} {
		unknown.receipt.State = api.CommandExecutionState(state)
		if outcome := activityOutcome(api.CommandActivityState(state), unknown.receipt.StatusCode); outcome == "" {
			t.Fatalf("missing outcome for %s", state)
		}
	}
}

func TestActivityInputBoundsAndScreenedValue(t *testing.T) {
	budget := &activityReadBudget{}
	raw := map[string]any{"command": "custom-helper", "cwd": strings.Repeat("x", 600), "path_targets": map[string]any{"read": []any{"safe/[REDACTED]"}}}
	reviewed, release, err := toolcontract.NewReviewedOperationInputs(t.Context(), budget, raw)
	testutil.FailErr(t, "encode screened fixture", err)
	value, err := activityArguments(t.Context(), []byte(reviewed.CanonicalArguments()), reviewed.ArgumentsDigest())
	testutil.FailErr(t, "read screened presentation", err)
	release()
	if len([]rune(stringArgument(value, "cwd"))) != 257 || activityPaths(value).Reads[0] != "safe/[REDACTED]" {
		t.Fatalf("bounded projection: %#v", value)
	}
	if budget.used != 0 {
		t.Fatal("input inspection leaked admission")
	}
	if _, err := activityArguments(t.Context(), []byte("[]"), "wrong"); err == nil {
		t.Fatal("accepted malformed input")
	}
	if _, err := budget.ReserveProgramState(context.Background(), 17<<20); err == nil {
		t.Fatal("accepted excessive state")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := budget.ReserveProgramState(ctx, 1); err == nil {
		t.Fatal("ignored cancellation")
	}
}

func TestActivityStructureKeepsStandaloneFailureAndBackgroundLaunch(t *testing.T) {
	process := activityFixture("process", "root", "command", "external", 0)
	helper := activityFixture("helper", "root", "sort", "sort", 10)
	job := activityFixture("job", "root", "program &", "", 20)
	job.receipt.JobHandle = "job:one"
	groups := activityGroups(process, helper, job)
	groups[1].counts.failed = 1
	values := composeActivityGroups(groups, activityProgramSettled)
	if len(values) != 3 || values[1].FailedCount != 1 || values[2].JobHandle != "job:one" || values[2].Outcome != "Started" || values[2].Phase != "execute" {
		t.Fatalf("lost host outcome: %+v", values)
	}
}

func TestSequentialSameSubPhaseOperationsFoldAndSplits(t *testing.T) {
	find := activityFixture("find", "root", "find", "find", 0)
	grep := activityFixture("grep", "root", "grep", "grep", 10)
	grep.arguments["path_targets"] = map[string]any{"read": []any{"a.go"}}
	sed := activityFixture("sed", "root", "sed", "sed", 20)
	sed.arguments["path_targets"] = map[string]any{"read": []any{"b.go"}}
	live := composeActivityGroups(activityGroups(find, grep), activityProgramRunning)
	settled := composeActivityGroups(activityGroups(find, grep, sed), activityProgramSettled)
	if len(live) != 1 || live[0].ID != "find" || len(live[0].Steps) != 2 {
		t.Fatalf("live sub-phase fold: %+v", live)
	}
	if len(settled) != 2 || settled[0].ID != live[0].ID || settled[0].Group != "Searching codebase" || settled[0].Phase != "inspect" || len(settled[0].Steps) != 2 || len(settled[0].ExecutionIDs) != 2 {
		t.Fatalf("settled search row: %+v", settled[0])
	}
	if settled[1].Group != "Reading files" || settled[1].ID != "sed" || len(settled[1].Steps) != 1 {
		t.Fatalf("settled read row: %+v", settled[1])
	}
}

func TestPhaseTransitionsKeepSeparateRows(t *testing.T) {
	read := activityFixture("sed", "root", "sed", "sed", 0)
	read.arguments["path_targets"] = map[string]any{"read": []any{"a.go"}}
	write := activityFixture("write", "root", "write", "write", 10)
	write.receipt.EffectClasses = []string{"mutation"}
	build := activityFixture("cargo", "root", "command", "external", 20)
	build.arguments["command"] = "cargo build"
	commit := activityFixture("commit", "root", "git_commit", "git commit", 30)
	values := composeActivityGroups(activityGroups(read, write, build, commit), activityProgramSettled)
	if len(values) != 4 {
		t.Fatalf("phase transitions collapsed: %+v", values)
	}
	for i, phase := range []api.CommandActivityPhase{"inspect", "mutate", "execute", "mutate"} {
		if values[i].Phase != phase {
			t.Fatalf("phase %d = %q, want %q", i, values[i].Phase, phase)
		}
	}
}

func TestExternalProcessesAndLaunchesStaySeparateRows(t *testing.T) {
	build := activityFixture("build", "root", "command", "external", 0)
	build.arguments["command"] = "cargo build"
	test := activityFixture("test", "root", "command", "external", 10)
	test.arguments["command"] = "cargo test"
	first := activityFixture("job1", "root", "program &", "", 20)
	first.receipt.JobHandle = "job:one"
	second := activityFixture("job2", "root", "program &", "", 30)
	second.receipt.JobHandle = "job:two"
	values := composeActivityGroups(activityGroups(build, test, first, second), activityProgramSettled)
	if len(values) != 4 || values[0].Subject != "cargo build" || values[1].Subject != "cargo test" || values[2].JobHandle != "job:one" || values[3].JobHandle != "job:two" || values[2].Steps[0].Command != "Start background job" {
		t.Fatalf("external work folded: %+v", values)
	}
}

func TestActivityStepsCarryActionLabels(t *testing.T) {
	read := activityFixture("sed", "root", "sed", "sed", 0)
	read.arguments["path_targets"] = map[string]any{"read": []any{"b.go"}}
	write := activityFixture("write", "root", "write", "write", 10)
	write.receipt.EffectClasses = []string{"mutation"}
	values := composeActivityGroups(activityGroups(read, write), activityProgramSettled)
	if values[0].Steps[0].Command != "Read file · b.go" || values[1].Steps[0].Command != "Write file · write" {
		t.Fatalf("step labels: %+v %+v", values[0].Steps[0], values[1].Steps[0])
	}
}

func withReads(input activityInput, paths ...string) activityInput {
	arguments := make(map[string]any, len(input.arguments)+1)
	for key, value := range input.arguments {
		arguments[key] = value
	}
	targets := make([]any, 0, len(paths))
	for _, path := range paths {
		targets = append(targets, path)
	}
	arguments["path_targets"] = map[string]any{"read": targets}
	input.arguments = arguments
	return input
}

func mutatingActivity(input activityInput) activityInput {
	input.receipt.Lifecycle = "effect_attempt"
	input.receipt.EffectClasses = nil
	return input
}

// assertActivityRule compares the presentation; the declared subject source is
// covered by the subject tests.
func assertActivityRule(t *testing.T, name string, input activityInput, want activityRule) {
	t.Helper()
	rule := activityPresentation(input)
	// Subject resolution is tested separately with the original arguments.
	rule.subject = ""
	if rule != want {
		t.Fatalf("%s: %+v, want %+v", name, rule, want)
	}
	group := activityGroups(input)[0]
	group.rule = activityPresentation(input)
	row := groupActivity(group)
	if row.HeadlineTier != want.headlineTier || row.Phase != want.phase {
		t.Errorf("%s: row phase/tier %s/%d, want %s/%d", name, row.Phase, row.HeadlineTier, want.phase, want.headlineTier)
	}
}

// AT-ACT-HOST-01: host sub-phase taxonomy for mapping, summarizing, file
// search, comparison, metadata, binary inspection, and directory context.
func TestActivityHostPresentationTaxonomy(t *testing.T) {
	cases := []struct {
		name  string
		input activityInput
		rule  activityRule
	}{
		{"summarize", activityFixture("s1", "root", "summarize", "summarize", 0), makeActivityRule("primary", groupSummarizingSource, "Summarize source", "inspect")},
		{"survey_repo", activityFixture("s2", "root", "survey_repo", "", 0), makeActivityRule("primary", groupMappingCodebase, "Map repository", "inspect")},
		{"repo-map", activityFixture("s3", "root", "command", "repo-map", 0), makeActivityRule("primary", groupMappingCodebase, "Map repository", "inspect")},
		{"outline", activityFixture("s4", "root", "command", "outline", 0), makeActivityRule("primary", groupMappingCodebase, "Outline symbols", "inspect")},
		{"ls", activityFixture("f1", "root", "list_dir", "ls", 0), makeActivityRule("primary", groupSearchingCodebase, "Find files", "inspect")},
		{"tree", activityFixture("f2", "root", "list_dir", "tree", 0), makeActivityRule("primary", groupSearchingCodebase, "Find files", "inspect")},
		{"diff", activityFixture("f3", "root", "diff", "diff", 0), makeActivityRule("primary", groupComparingFiles, "Compare files", "inspect")},
		{"cmp", activityFixture("f4", "root", "command", "cmp", 0), makeActivityRule("primary", groupComparingFiles, "Compare files", "inspect")},
		{"stat", activityFixture("m1", "root", "stat", "stat", 0), makeActivityRule("primary", groupCheckingFileMetadata, "Check file info", "inspect")},
		{"wc", withReads(activityFixture("m2", "root", "wc", "wc", 0), "a.go"), makeActivityRule("primary", groupCheckingFileMetadata, "Check file info", "inspect")},
		{"du", activityFixture("m3", "root", "command", "du", 0), makeActivityRule("primary", groupCheckingFileMetadata, "Check file info", "inspect")},
		{"df", activityFixture("m4", "root", "command", "df", 0), makeActivityRule("primary", groupCheckingFileMetadata, "Check file info", "inspect")},
		{"sha256sum", activityFixture("m5", "root", "command", "sha256sum", 0), makeActivityRule("primary", groupCheckingFileMetadata, "Check file info", "inspect")},
		{"hexdump", withReads(activityFixture("b1", "root", "command", "hexdump", 0), "a.bin"), makeActivityRule("primary", groupReadingFiles, "Inspect binary", "inspect")},
		{"xxd", withReads(activityFixture("b2", "root", "command", "xxd", 0), "a.bin"), makeActivityRule("primary", groupReadingFiles, "Inspect binary", "inspect")},
		{"file", withReads(activityFixture("b3", "root", "command", "file", 0), "a.bin"), makeActivityRule("primary", groupReadingFiles, "Inspect binary", "inspect")},
		{"cd", activityFixture("c1", "root", "cd", "cd", 0), makeActivityRule("context", groupInspectingEnvironment, "Change directory", "inspect")},
		{"tar-list", withReads(activityFixture("a1", "root", "command", "tar", 0), "bundle.tar"), makeActivityRule("primary", groupCheckingFileMetadata, "List archive", "inspect")},
		{"zcat", withReads(activityFixture("a2", "root", "command", "zcat", 0), "log.gz"), makeActivityRule("primary", groupReadingFiles, "Read file", "inspect")},
	}
	for _, entry := range cases {
		assertActivityRule(t, entry.name, entry.input, entry.rule)
	}
}

// AT-ACT-HOST-02: git sub-phase taxonomy across mutating and read-only forms.
func TestActivityHostGitTaxonomy(t *testing.T) {
	git := func(id, operation, command string) activityInput {
		return activityFixture(id, "root", operation, command, 0)
	}
	cases := []struct {
		name  string
		input activityInput
		rule  activityRule
	}{
		{"git-grep", git("g1", "command", "git grep"), makeActivityRule("primary", groupSearchingCodebase, "Search text", "inspect")},
		{"git-fetch", git("g2", "git_fetch", "git fetch"), makeActivityRule("primary", groupSyncingGitRemote, "Sync Git remote", "execute")},
		{"git-pull", mutatingActivity(git("g3", "command", "git pull")), makeActivityRule("primary", groupSyncingGitRemote, "Sync Git remote", "execute")},
		{"git-push", mutatingActivity(git("g4", "command", "git push")), makeActivityRule("primary", groupSyncingGitRemote, "Sync Git remote", "execute")},
		{"git-clone", git("g5", "command", "git clone"), makeActivityRule("primary", groupSyncingGitRemote, "Sync Git remote", "execute")},
		{"git-ls-remote", git("g6", "command", "git ls-remote"), makeActivityRule("primary", groupSyncingGitRemote, "Sync Git remote", "execute")},
		{"commit-operation", mutatingActivity(git("g7", "git_commit", "git commit")), makeActivityRule("primary", groupRecordingGitChanges, "Create commit", "mutate")},
		{"commit-command", mutatingActivity(git("g8", "git commit", "git commit")), makeActivityRule("primary", groupRecordingGitChanges, "Create commit", "mutate")},
		{"git-add", mutatingActivity(git("g9", "git_add", "git add")), makeActivityRule("primary", groupRecordingGitChanges, "Stage changes", "mutate")},
		{"git-rm", mutatingActivity(git("g10", "command", "git rm")), makeActivityRule("primary", groupRecordingGitChanges, "Stage changes", "mutate")},
		{"git-mv", mutatingActivity(git("g11", "command", "git mv")), makeActivityRule("primary", groupRecordingGitChanges, "Stage changes", "mutate")},
		{"git-checkout", mutatingActivity(git("g12", "git_checkout", "git checkout")), makeActivityRule("primary", groupManagingGitBranches, "Switch branch", "mutate")},
		{"git-switch", mutatingActivity(git("g13", "command", "git switch")), makeActivityRule("primary", groupManagingGitBranches, "Switch branch", "mutate")},
		{"git-worktree", mutatingActivity(git("g14", "command", "git worktree")), makeActivityRule("primary", groupManagingGitBranches, "Switch branch", "mutate")},
		{"git-merge", mutatingActivity(git("g15", "git_merge", "git merge")), makeActivityRule("primary", groupManagingGitBranches, "Merge or rebase", "mutate")},
		{"git-rebase", mutatingActivity(git("g16", "command", "git rebase")), makeActivityRule("primary", groupManagingGitBranches, "Merge or rebase", "mutate")},
		{"git-cherry-pick", mutatingActivity(git("g17", "command", "git cherry-pick")), makeActivityRule("primary", groupManagingGitBranches, "Merge or rebase", "mutate")},
		{"git-apply-mutating", mutatingActivity(git("g18", "command", "git apply")), makeActivityRule("primary", groupManagingGitBranches, "Merge or rebase", "mutate")},
		{"git-stash", mutatingActivity(git("g19", "git_stash", "git stash")), makeActivityRule("primary", groupManagingGitBranches, "Stash or restore", "mutate")},
		{"git-restore", mutatingActivity(git("g20", "command", "git restore")), makeActivityRule("primary", groupManagingGitBranches, "Stash or restore", "mutate")},
		{"git-reset", mutatingActivity(git("g21", "command", "git reset")), makeActivityRule("primary", groupManagingGitBranches, "Stash or restore", "mutate")},
		{"git-revert", mutatingActivity(git("g22", "command", "git revert")), makeActivityRule("primary", groupManagingGitBranches, "Stash or restore", "mutate")},
		{"git-clean", mutatingActivity(git("g23", "command", "git clean")), makeActivityRule("primary", groupManagingGitBranches, "Stash or restore", "mutate")},
		{"git-status", git("g24", "git_status", "git status"), makeActivityRule("primary", groupInspectingGit, "Check Git status", "inspect")},
		{"git-diff", git("g25", "git_diff", "git diff"), makeActivityRule("primary", groupInspectingGit, "Compare Git changes", "inspect")},
		{"git-show", git("g26", "git_show", "git show"), makeActivityRule("primary", groupInspectingGit, "Compare Git changes", "inspect")},
		{"git-cat-file", git("g27", "command", "git cat-file"), makeActivityRule("primary", groupInspectingGit, "Compare Git changes", "inspect")},
		{"git-apply-readonly", git("g28", "command", "git apply"), makeActivityRule("primary", groupInspectingGit, "Compare Git changes", "inspect")},
		{"git-log", git("g29", "git_log", "git log"), makeActivityRule("primary", groupInspectingGit, "Read Git history", "inspect")},
		{"git-blame", git("g30", "git_blame", "git blame"), makeActivityRule("primary", groupInspectingGit, "Read Git history", "inspect")},
		{"git-bisect-start", git("g31", "command", "git bisect start"), makeActivityRule("primary", groupInspectingGit, "Read Git history", "inspect")},
		{"git-branch", git("g32", "git_branches", "git branch"), makeActivityRule("primary", groupInspectingGit, "List Git refs", "inspect")},
		{"git-tag", git("g33", "command", "git tag"), makeActivityRule("primary", groupInspectingGit, "List Git refs", "inspect")},
		{"git-stash-list", git("g34", "git_stash_list", "git stash list"), makeActivityRule("primary", groupInspectingGit, "List Git refs", "inspect")},
		{"git-worktree-list", git("g35", "command", "git worktree list"), makeActivityRule("primary", groupInspectingGit, "List Git refs", "inspect")},
		{"git-rm-dry-run", git("g36", "command", "git rm"), makeActivityRule("primary", groupInspectingGit, "List Git refs", "inspect")},
	}
	for _, entry := range cases {
		assertActivityRule(t, entry.name, entry.input, entry.rule)
	}
}

// AT-ACT-HOST-03a+b: summarize and survey subjects carry focus and bundle.
func TestActivitySubjectCarriesFocusAndBundle(t *testing.T) {
	summarize := activityFixture("sum", "root", "summarize", "summarize", 0)
	summarize.arguments["focus"] = "Explain the high-level architecture"
	if subject := activitySubject(withReads(summarize, "lycaon")); subject != "lycaon — Explain the high-level architecture" {
		t.Fatalf("summarize focus subject: %q", subject)
	}
	if subject := activitySubject(summarize); subject != "Explain the high-level architecture" {
		t.Fatalf("summarize focus-only subject: %q", subject)
	}
	if subject := activitySubject(withReads(activityFixture("sum2", "root", "summarize", "summarize", 0), "lycaon")); subject != "lycaon" {
		t.Fatalf("summarize reads-only subject: %q", subject)
	}
	task := activityFixture("sum3", "root", "summarize", "summarize", 0)
	task.arguments["task"] = "Summarize the diff"
	if subject := activitySubject(task); subject != "Summarize the diff" {
		t.Fatalf("summarize task subject: %q", subject)
	}
	survey := activityFixture("srv", "root", "survey_repo", "", 0)
	survey.arguments["bundle"] = "layout_overview"
	if subject := activitySubject(withReads(survey, "lycaon")); subject != "lycaon · layout_overview" {
		t.Fatalf("survey bundle subject: %q", subject)
	}
	repoMap := activityFixture("map", "root", "command", "repo-map", 0)
	repoMap.arguments["bundle"] = "layout_overview"
	if subject := activitySubject(withReads(repoMap, "lycaon")); subject != "lycaon · layout_overview" {
		t.Fatalf("repo-map bundle subject: %q", subject)
	}
	if subject := activitySubject(withReads(activityFixture("srv2", "root", "survey_repo", "", 0), "lycaon")); subject != "lycaon" {
		t.Fatalf("survey reads-only subject: %q", subject)
	}
	bundleOnly := activityFixture("srv3", "root", "survey_repo", "", 0)
	bundleOnly.arguments["bundle"] = "layout_overview"
	if subject := activitySubject(bundleOnly); subject != "layout_overview" {
		t.Fatalf("survey bundle-only subject: %q", subject)
	}
}

// AT-ACT-HOST-03c: focus and bundle options survive the screened input round
// trip and format into subjects end to end.
func TestActivityArgumentsExtractFocusAndBundleOptions(t *testing.T) {
	budget := &activityReadBudget{}
	raw := map[string]any{
		"path": "lycaon",
		"options": []any{
			map[string]any{"spellings": []any{"--focus"}, "value_role": "text", "values": []any{"Explain the high-level architecture"}},
			map[string]any{"spellings": []any{"--bundle"}, "value_role": "text", "values": []any{"layout_overview"}},
		},
		"path_targets": map[string]any{"read": []any{"lycaon"}},
	}
	reviewed, release, err := toolcontract.NewReviewedOperationInputs(t.Context(), budget, raw)
	testutil.FailErr(t, "encode focus fixture", err)
	value, err := activityArguments(t.Context(), []byte(reviewed.CanonicalArguments()), reviewed.ArgumentsDigest())
	testutil.FailErr(t, "read focus presentation", err)
	release()
	if value["focus"] != "Explain the high-level architecture" || value["bundle"] != "layout_overview" {
		t.Fatalf("option extraction: %#v", value)
	}
	if budget.used != 0 {
		t.Fatal("input inspection leaked admission")
	}
	summarize := activityFixture("sum", "root", "summarize", "summarize", 0)
	summarize.arguments = value
	if subject := activitySubject(summarize); subject != "lycaon — Explain the high-level architecture" {
		t.Fatalf("decoded summarize subject: %q", subject)
	}
	survey := activityFixture("srv", "root", "survey_repo", "", 0)
	survey.arguments = value
	if subject := activitySubject(survey); subject != "lycaon · layout_overview" {
		t.Fatalf("decoded survey subject: %q", subject)
	}
}

// AT-ACT-FOLD-01: sub-phase rows fold within a group and split across groups.
func TestActivityFoldSubPhasesAcrossProgram(t *testing.T) {
	find := activityFixture("find", "root", "find", "find", 0)
	rg := activityFixture("rg", "root", "grep", "rg", 10)
	rg = withReads(rg, "lycaon")
	summarize := activityFixture("summarize", "root", "summarize", "summarize", 20)
	summarize = withReads(summarize, "lycaon")
	summarize.arguments["focus"] = "arch"
	sed := activityFixture("sed", "root", "sed", "sed", 30)
	sed = withReads(sed, "b.go")
	values := composeActivityGroups(activityGroups(find, rg, summarize, sed), activityProgramSettled)
	if len(values) != 3 {
		t.Fatalf("sub-phase rows: %+v", values)
	}
	if values[0].Group != "Searching codebase" || values[0].ID != "find" || len(values[0].Steps) != 2 || values[0].Steps[0].Command != "Find files · find" || values[0].Steps[1].Command != "Search text · lycaon" {
		t.Fatalf("search row: %+v", values[0])
	}
	if values[1].Group != "Summarizing source" || values[1].ID != "summarize" || len(values[1].Steps) != 1 || values[1].Steps[0].Command != "Summarize source · lycaon — arch" {
		t.Fatalf("summarize row: %+v", values[1])
	}
	if values[2].Group != "Reading files" || values[2].ID != "sed" || len(values[2].Steps) != 1 || values[2].Steps[0].Command != "Read file · b.go" {
		t.Fatalf("read row: %+v", values[2])
	}
}

func launchedGroups(child activityInput, counts activityCounts) []activityGroup {
	launch := activityFixture("job", "root", "program &", "", 0)
	launch.receipt.JobHandle = "registry-handle"
	return []activityGroup{
		{input: launch, key: activityKey{launch: "job"}, parent: activityKey{node: "root"}, ordinal: 1, counts: activityCounts{total: 1}},
		{input: child, key: activityKey{node: child.receipt.ID}, parent: activityKey{launch: "job"}, ordinal: 2, counts: counts},
	}
}

func TestLaunchWithoutRecordedJobWorkReportsItsStart(t *testing.T) {
	launch := activityFixture("job", "root", "program &", "", 0)
	groups := []activityGroup{{input: launch, key: activityKey{launch: "job"}, parent: activityKey{node: "root"}, ordinal: 1, counts: activityCounts{total: 1}}}
	values := composeActivityGroups(groups, activityProgramRunning)
	if len(values) != 1 || values[0].Outcome == activityStateOutcome("completed") {
		t.Fatalf("unstarted job reported finished: %+v", values)
	}
}

func TestLaunchIsNamedByItsJobsFirstProcess(t *testing.T) {
	server := activityFixture("server", "job", "command", "external", 0)
	server.arguments["command"] = "python3 -m http.server 8000"
	log := activityFixture("log", "job", "write", "write", 10)
	log.receipt.EffectClasses = []string{"mutation"}
	log.arguments["path_targets"] = map[string]any{"read": []any{}, "write": []any{"server.log"}}
	groups := launchedGroups(server, activityCounts{total: 1, running: 1})
	groups = append(groups, activityGroup{input: log, key: activityKey{node: "log"}, parent: activityKey{launch: "job"}, ordinal: 3, counts: activityCounts{total: 1}})
	values := composeActivityGroups(groups, activityProgramRunning)
	if len(values) != 1 || values[0].Subject != server.arguments["command"] {
		t.Fatalf("launch = %+v", values)
	}
}

func redirectFixture(id, operator, path string, start int) activityInput {
	write := activityFixture(id, "root", "write", "", start)
	write.receipt.EffectMode, write.receipt.NativeCommand, write.receipt.Command = "publication", operator, operator+" "+path
	write.receipt.EffectClasses = []string{"mutation"}
	write.arguments["path_targets"] = map[string]any{"read": []any{}, "write": []any{path}}
	return write
}

func producerFixture(id string, start int) activityInput {
	producer := activityFixture(id, "root", "printf", "printf", start)
	producer.receipt.EffectClasses = []string{"mutation"}
	return producer
}

func externalProcessFixture(id, parent, command string, code *int, state string, start int) activityInput {
	input := activityFixture(id, parent, "command", "external", start)
	input.arguments["command"] = command
	input.receipt.State = api.CommandExecutionState(state)
	input.receipt.StatusCode = code
	return input
}

// A01: a single external process copies its own exit code onto the activity;
// native operations and launches do not.
func TestExternalProcessCarriesOwnExitCode(t *testing.T) {
	zero, three := 0, 3
	okProc := externalProcessFixture("p0", "root", "gen-check-9f2a --verify", &zero, "completed", 0)
	failProc := externalProcessFixture("p3", "root", "gen-check-9f2a --strict", &three, "failed", 10)
	read := withReads(activityFixture("r1", "root", "sed", "sed", 20), "a.go")

	groups := activityGroups(okProc, failProc, read)
	groups[1].counts.failed = 1
	activities := composeActivityGroups(groups, activityProgramSettled)
	if len(activities) != 3 {
		t.Fatalf("activities = %+v", activities)
	}
	if activities[0].State != "completed" || activities[0].StatusCode == nil || *activities[0].StatusCode != 0 {
		t.Fatalf("exited 0 process = %+v", activities[0])
	}
	if activities[1].State != "failed" || activities[1].StatusCode == nil || *activities[1].StatusCode != 3 {
		t.Fatalf("exited 3 process = %+v", activities[1])
	}
	if activities[2].State != "completed" || activities[2].StatusCode != nil {
		t.Fatalf("native read should carry no status code: %+v", activities[2])
	}
}

// A02: exit code is suppressed when absent, when the output reader closed
// early, or when it contradicts the aggregate state; host-accepted nonzero
// exits remain on completed activities.
func TestProcessExitCodeSuppressedWhenInapplicable(t *testing.T) {
	zero, three, sigpipe := 0, 3, 141

	t.Run("missing code", func(t *testing.T) {
		proc := externalProcessFixture("p", "root", "gen-tool", nil, "completed", 0)
		got := composeActivityGroups(activityGroups(proc), activityProgramSettled)
		if len(got) != 1 || got[0].State != "completed" || got[0].StatusCode != nil {
			t.Fatalf("missing code = %+v", got)
		}
	})

	t.Run("early consumer close suppresses signal code", func(t *testing.T) {
		proc := externalProcessFixture("p", "root", "gen-tool", &sigpipe, "completed", 0)
		groups := activityGroups(proc)
		groups[0].counts.closed = 1
		got := composeActivityGroups(groups, activityProgramSettled)
		if len(got) != 1 || got[0].State != "completed" || got[0].StatusCode != nil {
			t.Fatalf("early close = %+v", got)
		}
	})

	t.Run("process exited 0 before later pipeline step failed", func(t *testing.T) {
		pipe := activityFixture("pipe", "root", "program |", "", 0)
		proc := externalProcessFixture("p", "pipe", "gen-tool", &zero, "completed", 0)
		sortStep := activityFixture("sort", "pipe", "sort", "sort", 10)
		sortStep.receipt.State = "failed"
		sortStep.receipt.StatusCode = &three
		groups := activityGroups(pipe, proc, sortStep)
		groups[2].counts.failed = 1
		got := composeActivityGroups(groups, activityProgramSettled)
		if len(got) != 1 || got[0].State != "failed" || got[0].StatusCode != nil {
			t.Fatalf("later step failure = %+v", got)
		}
	})

	t.Run("failed process with zero representative code carries no code", func(t *testing.T) {
		proc := externalProcessFixture("p", "root", "gen-tool", &zero, "failed", 0)
		groups := activityGroups(proc)
		groups[0].counts.failed = 1
		got := composeActivityGroups(groups, activityProgramSettled)
		if len(got) != 1 || got[0].State != "failed" || got[0].StatusCode != nil {
			t.Fatalf("contradictory zero = %+v", got)
		}
	})

	t.Run("completed process with host-accepted nonzero exit keeps code", func(t *testing.T) {
		proc := externalProcessFixture("p", "root", "gen-tool", &three, "completed", 0)
		groups := activityGroups(proc)
		groups[0].counts.failed = 1
		groups[0].counts.utilityFailures = 1
		got := composeActivityGroups(groups, activityProgramSucceeded)
		if len(got) != 1 || got[0].State != "completed" || got[0].StatusCode == nil || *got[0].StatusCode != 3 {
			t.Fatalf("accepted nonzero = %+v", got)
		}
	})
}

// A03: a process run multiple times in a loop omits one run's exit code and
// records its repetition and failure counts for the steps fact.
func TestRepeatedProcessOmitsSingleRunExitCode(t *testing.T) {
	zero, three := 0, 3
	proc := externalProcessFixture("loop-proc", "root", "gen-loop-worker", &three, "failed", 0)
	groups := activityGroups(proc)
	groups[0].counts.total = 4
	groups[0].counts.failed = 1
	got := composeActivityGroups(groups, activityProgramSettled)
	if len(got) != 1 || got[0].State != "failed" || got[0].StatusCode != nil || got[0].Repetitions != 4 || got[0].ExecutionCount != 4 || got[0].FailedCount != 1 {
		t.Fatalf("repeated failing process = %+v", got)
	}

	okProc := externalProcessFixture("loop-ok", "root", "gen-loop-worker", &zero, "completed", 0)
	okGroups := activityGroups(okProc)
	okGroups[0].counts.total = 3
	okGot := composeActivityGroups(okGroups, activityProgramSettled)
	if len(okGot) != 1 || okGot[0].State != "completed" || okGot[0].StatusCode != nil || okGot[0].Repetitions != 3 || okGot[0].ExecutionCount != 3 {
		t.Fatalf("repeated passing process = %+v", okGot)
	}
}

// A04: a compound command with reads, adjacent processes and a write preserves
// row membership, order, IDs and folding while adding per-process exit codes.
func TestCompoundCommandPreservesRowsOrderIDsAndFolding(t *testing.T) {
	zero, three := 0, 3
	readA := withReads(activityFixture("read-a", "root", "sed", "sed", 0), "a.go")
	readB := withReads(activityFixture("read-b", "root", "sed", "sed", 10), "b.go")
	procA := externalProcessFixture("proc-a", "root", "gen-alpha", &zero, "completed", 20)
	procB := externalProcessFixture("proc-b", "root", "gen-beta", &three, "failed", 30)
	write := activityFixture("write-out", "root", "write", "write", 40)
	write.receipt.EffectClasses = []string{"mutation"}
	write.arguments["path_targets"] = map[string]any{"read": []any{}, "write": []any{"out.txt"}}

	groups := activityGroups(readA, readB, procA, procB, write)
	groups[3].counts.failed = 1
	got := composeActivityGroups(groups, activityProgramSettled)
	if len(got) != 4 {
		t.Fatalf("row count = %d, want 4: %+v", len(got), got)
	}
	wantIDs := []string{"read-a", "proc-a", "proc-b", "write-out"}
	wantPhases := []api.CommandActivityPhase{"inspect", "execute", "execute", "mutate"}
	for i := range wantIDs {
		if got[i].ID != wantIDs[i] || got[i].Phase != wantPhases[i] {
			t.Fatalf("row %d = (id=%q phase=%q), want (id=%q phase=%q)", i, got[i].ID, got[i].Phase, wantIDs[i], wantPhases[i])
		}
	}
	if len(got[0].Steps) != 2 || got[0].ExecutionCount != 2 || got[0].StatusCode != nil {
		t.Fatalf("folded reads = %+v", got[0])
	}
	if len(got[1].Steps) != 1 || got[1].StatusCode == nil || *got[1].StatusCode != 0 {
		t.Fatalf("first process = %+v", got[1])
	}
	if len(got[2].Steps) != 1 || got[2].State != "failed" || got[2].StatusCode == nil || *got[2].StatusCode != 3 {
		t.Fatalf("second process = %+v", got[2])
	}
	if len(got[3].Steps) != 1 || got[3].StatusCode != nil {
		t.Fatalf("write = %+v", got[3])
	}
}

// A04, A05, A06, A07: process_target distinguishes external process rows,
// shortens a leading unquoted executable path, keeps quoted paths unchanged,
// propagates to background launches, preserves folding, and keeps screened text.
func TestActivityProcessTargetRulesAndCompoundFolding(t *testing.T) {
	read1 := withReads(activityFixture("r1", "root", "sed", "sed", 0), "a.go")
	read2 := withReads(activityFixture("r2", "root", "sed", "sed", 5), "b.go")

	build := activityFixture("p1", "root", "command", "external", 10)
	build.arguments["command"] = "swift build"
	build.arguments["executable"] = "swift"

	test := activityFixture("p2", "root", "command", "external", 20)
	test.arguments["command"] = "/usr/bin/swift test --filter Foo"
	test.arguments["executable"] = "/usr/bin/swift"

	quoted := activityFixture("p3", "root", "command", "external", 30)
	quoted.arguments["command"] = "'/Applications/My App/tool' --version"
	quoted.arguments["executable"] = "/Applications/My App/tool"

	prefixed := activityFixture("p4", "root", "command", "external", 40)
	prefixed.arguments["command"] = "env FOO=1 /usr/bin/swift\n--version"
	prefixed.arguments["executable"] = "/usr/bin/swift"

	write := activityFixture("w1", "root", "write", "write", 50)
	write.receipt.EffectClasses = []string{"mutation"}
	write.arguments["path_targets"] = map[string]any{"read": []any{}, "write": []any{"out.txt"}}

	values := composeActivityGroups(activityGroups(read1, read2, build, test, quoted, prefixed, write), activityProgramSettled)
	if len(values) != 6 {
		t.Fatalf("expected 6 rows (folded reads, 4 processes, write), got %d: %+v", len(values), values)
	}
	if values[0].ID != "r1" || values[0].Label != "Read file" || len(values[0].Steps) != 2 || values[0].ProcessTarget != "" {
		t.Fatalf("folded reads changed: %+v", values[0])
	}
	wantTargets := []struct {
		id     string
		target string
	}{
		{"p1", "swift build"},
		{"p2", "swift test --filter Foo"},
		{"p3", "'/Applications/My App/tool' --version"},
		{"p4", "env FOO=1 /usr/bin/swift --version"},
	}
	for i, want := range wantTargets {
		got := values[i+1]
		if got.ID != want.id || got.Label != "Run process" || got.ProcessTarget != want.target {
			t.Fatalf("row %d: id=%q label=%q target=%q, want id=%q target=%q", i+1, got.ID, got.Label, got.ProcessTarget, want.id, want.target)
		}
	}
	if values[5].ID != "w1" || values[5].Label != "Write file" || values[5].ProcessTarget != "" {
		t.Fatalf("write row changed: %+v", values[5])
	}

	// Background launch takes process_target from the first process it ran.
	server := activityFixture("server", "job", "command", "external", 0)
	server.arguments["command"] = "/usr/local/bin/python3 -m http.server 8000"
	server.arguments["executable"] = "/usr/local/bin/python3"
	launched := composeActivityGroups(launchedGroups(server, activityCounts{total: 1, running: 1}), activityProgramRunning)
	if len(launched) != 1 || launched[0].Label != "Start background job" || launched[0].ProcessTarget != "python3 -m http.server 8000" {
		t.Fatalf("background launch target: %+v", launched)
	}

	// Reviewed executable and screened command survive activityArguments round-trip.
	budget := &activityReadBudget{}
	raw := map[string]any{
		"command":    "/usr/bin/curl -H 'Authorization: {{paintedwolf-secret:123e4567-e89b-42d3-a456-426614174000}}' https://example.test",
		"executable": "/usr/bin/curl",
	}
	reviewed, release, err := toolcontract.NewReviewedOperationInputs(t.Context(), budget, raw)
	testutil.FailErr(t, "encode process fixture", err)
	decoded, err := activityArguments(t.Context(), []byte(reviewed.CanonicalArguments()), reviewed.ArgumentsDigest())
	testutil.FailErr(t, "decode process fixture", err)
	release()
	if stringArgument(decoded, "executable") != "/usr/bin/curl" {
		t.Fatalf("decoded executable = %q, want /usr/bin/curl", stringArgument(decoded, "executable"))
	}
	proc := activityFixture("secret-proc", "root", "command", "external", 0)
	proc.arguments = decoded
	gotSecret := composeActivityGroups(activityGroups(proc), activityProgramSettled)
	if len(gotSecret) != 1 || gotSecret[0].ProcessTarget != "curl -H 'Authorization: {{paintedwolf-secret:123e4567-e89b-42d3-a456-426614174000}}' https://example.test" {
		t.Fatalf("screened process target = %+v", gotSecret)
	}
}

func TestActivityProcessTargetPreservesInteriorSpacesAndRejectsLookalikePrefix(t *testing.T) {
	singleSpace := activityFixture("sp1", "root", "command", "external", 0)
	singleSpace.arguments["command"] = "/usr/bin/swift test --filter 'a b'"
	singleSpace.arguments["executable"] = "/usr/bin/swift"

	doubleSpace := activityFixture("sp2", "root", "command", "external", 10)
	doubleSpace.arguments["command"] = "/usr/bin/swift test --filter 'a  b'"
	doubleSpace.arguments["executable"] = "/usr/bin/swift"

	quotedDoubleSpace := activityFixture("sp3", "root", "command", "external", 20)
	quotedDoubleSpace.arguments["command"] = "'/Applications/My  App/tool' --flag 'x  y'"
	quotedDoubleSpace.arguments["executable"] = "/Applications/My  App/tool"

	lookalikePy := activityFixture("lk1", "root", "command", "external", 30)
	lookalikePy.arguments["command"] = "/usr/bin/python3 script.py"
	lookalikePy.arguments["executable"] = "/usr/bin/python"

	lookalikeFoo := activityFixture("lk2", "root", "command", "external", 40)
	lookalikeFoo.arguments["command"] = "/usr/bin/foobar --check"
	lookalikeFoo.arguments["executable"] = "/usr/bin/foo"

	values := composeActivityGroups(activityGroups(singleSpace, doubleSpace, quotedDoubleSpace, lookalikePy, lookalikeFoo), activityProgramSettled)
	if len(values) != 5 {
		t.Fatalf("expected 5 process rows, got %d: %+v", len(values), values)
	}
	want := []string{
		"swift test --filter 'a b'",
		"swift test --filter 'a  b'",
		"'/Applications/My  App/tool' --flag 'x  y'",
		"/usr/bin/python3 script.py",
		"/usr/bin/foobar --check",
	}
	for i, expected := range want {
		if values[i].ProcessTarget != expected {
			t.Fatalf("row %d process_target = %q, want %q", i, values[i].ProcessTarget, expected)
		}
	}
	if values[0].ProcessTarget == values[1].ProcessTarget {
		t.Fatalf("single and double interior spaces collapsed to identical target: %q", values[0].ProcessTarget)
	}
}

func composeActivityGroups(groups []activityGroup, state activityProgramState) []api.CommandActivity {
	declared, err := loadActivityDeclarations()
	if err != nil {
		panic(err)
	}
	return composeActivityGroupsWith(declared, groups, state)
}

func activityPresentation(input activityInput) activityRule {
	declared, err := loadActivityDeclarations()
	if err != nil {
		panic(err)
	}
	return activityPresentationWith(declared, input)
}

func activitySubject(input activityInput) string {
	return activitySubjectForRule(input, activityPresentation(input))
}

func TestReadProgramActivitiesPropagatesDeclarationLoadError(t *testing.T) {
	wantErr := errors.New("activity declarations unavailable")
	got, err := readProgramActivitiesWith(context.Background(), nil, api.CommandProgramReceipt{
		ID:    "prog-err",
		State: api.CommandProgramStateCompleted,
	}, nil, func() (activityDeclarations, error) {
		return activityDeclarations{}, wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("readProgramActivitiesWith err = %v, want %v", err, wantErr)
	}
	if got != nil {
		t.Fatalf("readProgramActivitiesWith returned fabricated activities on load error: %+v", got)
	}
}
