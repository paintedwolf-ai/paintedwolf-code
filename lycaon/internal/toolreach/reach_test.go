package toolreach

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestStatusFollowsTheFrozenRequest(t *testing.T) {
	plan := toolsurface.Compile([]string{"command", LoaderTool}, []string{"task"})
	withLoader := Freeze([]string{"command", LoaderTool}, plan)
	withoutLoader := Freeze([]string{"command"}, plan)
	cases := []struct {
		request Request
		tool    string
		want    Status
	}{
		{withLoader, "command", Callable},
		{withLoader, "task", Loadable},
		{withLoader, "absent", Absent},
		{withoutLoader, "task", Absent},
		{Request{}, "command", Absent},
	}
	for _, tc := range cases {
		if got := tc.request.Status(tc.tool); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.tool, got, tc.want)
		}
	}
}

func TestSequenceLoadsADeferredTargetFirst(t *testing.T) {
	request := Freeze([]string{LoaderTool}, toolsurface.Compile([]string{LoaderTool}, []string{"task"}))
	call := Call{Tool: "task", Partial: true}
	got, ok := request.Sequence(t.Context(), call)
	if !ok || !reflect.DeepEqual(got, []Call{Load("task"), call}) {
		t.Fatalf("sequence = %#v, %v", got, ok)
	}
	if _, ok := request.Sequence(t.Context(), Call{Tool: "absent"}); ok {
		t.Fatal("an unreachable call produced a sequence")
	}
}

func TestDeferredReachFollowsTheProjectedLoader(t *testing.T) {
	plan := toolsurface.Compile([]string{LoaderTool}, []string{"web_search", "command", "python"})
	projected := map[string]map[string]any{
		LoaderTool: {"properties": map[string]any{
			"need": map[string]any{"type": "string", "enum": []string{"python"}},
		}},
	}
	request := Freeze([]string{LoaderTool}, plan).WithSchemas(projected)
	for _, tool := range []string{"web_search", "command", "python"} {
		want := Absent
		if tool == "python" {
			want = Loadable
		}
		if got := request.Status(tool); got != want {
			t.Errorf("Status(%q) = %v, want %v", tool, got, want)
		}
		if _, ok := request.Sequence(t.Context(), Load(tool)); ok != (want == Loadable) {
			t.Errorf("Sequence(%q) admitted = %v, want %v", tool, ok, want == Loadable)
		}
	}
}

func TestCallTextShowsNestedArgumentsAndPartialCalls(t *testing.T) {
	call := Call{Tool: "command", Partial: true, Args: map[string]any{
		"capability_request": map[string]any{"read_path": "/supplied"},
		"background":         true,
	}}
	want := "`command(background=true, capability_request.read_path=\"/supplied\", …)`"
	if got := call.Text(); got != want {
		t.Fatalf("text = %s", got)
	}
}

func TestAcceptsFieldAndSequenceRequireAuthoritativeSchemasAndValidateEmptyMaps(t *testing.T) {
	plan := toolsurface.Compile([]string{LoaderTool}, []string{"command", "web_search"})
	missingSchemaCallable := Offered([]string{"command", "web_search"})
	if missingSchemaCallable.AcceptsField("command", "capability_request.process_control") {
		t.Fatal("missing schema map on callable tool must fail closed")
	}
	if missingSchemaCallable.AcceptsEnumValue("web_search", "response_type", "secret") {
		t.Fatal("missing schema map on callable enum check must fail closed")
	}

	missingSchemaLoadable := Freeze([]string{LoaderTool}, plan)
	if missingSchemaLoadable.AcceptsField("command", "capability_request.process_control") {
		t.Fatal("loadable tool without projected schema must fail closed")
	}
	seq, ok := missingSchemaLoadable.Sequence(t.Context(), Call{
		Tool: "web_search", Partial: true, Args: map[string]any{"response_type": "secret"},
	})
	if !ok || !reflect.DeepEqual(seq, []Call{Load("web_search")}) {
		t.Fatalf("loadable tool without schema must retain loader only: %#v, %v", seq, ok)
	}

	narrowSchemas := map[string]map[string]any{
		"command": {
			"properties": map[string]any{
				"command": map[string]any{"type": "string"},
			},
		},
		"web_search": {
			"properties": map[string]any{
				"response_type": map[string]any{"type": "string", "enum": []string{"text", "choice"}},
			},
		},
	}
	emptyObjCall := Call{
		Tool: "command", Partial: true,
		Args: map[string]any{"command": "ps", "capability_request": map[string]any{}},
	}
	if _, ok := Offered([]string{"command"}).WithSchemas(narrowSchemas).Sequence(t.Context(), emptyObjCall); ok {
		t.Fatal("callable tool with pruned capability_request admitted empty nested object")
	}
	if _, ok := Freeze([]string{LoaderTool}, plan).WithSchemas(narrowSchemas).Sequence(t.Context(), emptyObjCall); ok {
		t.Fatal("loadable tool with pruned capability_request admitted empty nested object")
	}
	if _, ok := Freeze([]string{LoaderTool}, plan).WithSchemas(narrowSchemas).Sequence(t.Context(), Call{
		Tool: "web_search", Partial: true, Args: map[string]any{"response_type": "secret"},
	}); ok {
		t.Fatal("loadable tool with narrowed enum admitted secret response_type")
	}
}

func TestProgramInvocationSeparatesMultiModeAndGitSubcommands(t *testing.T) {
	genericGitAndTar := Offered([]string{"command"}).WithPrograms(func(name string) bool {
		return name == "git" || name == "tar" || name == "unzip" || name == "sed"
	})
	if genericGitAndTar.ProgramInvocation(t.Context(), "git", "config", "--list") {
		t.Fatal("generic git reach must not admit git config")
	}
	if !genericGitAndTar.ProgramInvocation(t.Context(), "tar", "-t", "-f", "a.tar") {
		t.Fatal("tar read reach must admit tar -t -f listing")
	}
	if genericGitAndTar.ProgramInvocation(t.Context(), "tar", "-x", "-f", "a.tar") {
		t.Fatal("generic tar reach without write mode admission must not admit tar -x -f extraction")
	}
	if !genericGitAndTar.ProgramInvocation(t.Context(), "unzip", "-p", "a.zip", "entry") {
		t.Fatal("unzip read reach must admit unzip -p stream inspection")
	}
	if !genericGitAndTar.ProgramInvocation(t.Context(), "sed", "p", "file.txt") {
		t.Fatal("sed read reach must admit sed p")
	}
	if genericGitAndTar.ProgramInvocation(t.Context(), "sed", "w out", "file.txt") {
		t.Fatal("sed read reach without w-command admission must reject sed 'w out'")
	}
	if genericGitAndTar.ProgramInvocation(t.Context(), "sed", "-i", ".bak", "s/a/b/", "file.txt") {
		t.Fatal("sed read reach must reject positional-suffix sed -i")
	}
	if genericGitAndTar.ProgramInvocation(t.Context(), "sed", "-f", "rules.sed", "file.txt") {
		t.Fatal("sed -f script-file reach must remain unknown")
	}
	if genericGitAndTar.ProgramMode("sed", "unknown-mode") || genericGitAndTar.ProgramMode("unknown-cmd", "always") {
		t.Fatal("unknown modes must fail closed")
	}

	fullModes := Offered([]string{"command"}).WithProgramTable(NewProgramTable(
		map[string]bool{"git": true, "git config": true, "tar": true, "sed": true},
		map[string]map[string]bool{
			"git config": {"query": true},
			"sed":        {"stream-script": true, "w-command": true, "-i": true},
			"tar":        {"listing-or-stream-decode": true, "create-extract-compress-decompress-to-path": true},
		},
	))
	if !fullModes.ProgramInvocation(t.Context(), "git", "config", "--get", "user.name") {
		t.Fatal("explicit git config query admission should allow git config --get")
	}
	if !fullModes.ProgramInvocation(t.Context(), "tar", "-x", "-f", "a.tar") {
		t.Fatal("explicit tar extraction mode admission should allow tar -x -f")
	}
	if !fullModes.ProgramInvocation(t.Context(), "sed", "p", "file.txt") || !fullModes.ProgramInvocation(t.Context(), "sed", "w out", "file.txt") {
		t.Fatal("writable sed mode admission should allow both sed p and sed 'w out'")
	}
	if !fullModes.ProgramInvocation(t.Context(), "sed", "-i", ".bak", "s/a/b/", "file.txt") {
		t.Fatal("in-place sed mode admission should allow positional-suffix sed -i .bak")
	}
	if fullModes.ProgramInvocation(t.Context(), "sed", "-i", ".bak", "s/a/b/") {
		t.Fatal("positional-suffix sed -i without file operand must fail closed")
	}
	if fullModes.ProgramInvocation(t.Context(), "sed", "-f", "rules.sed", "file.txt") {
		t.Fatal("sed -f without -i must remain unknown where file contents determine the mode")
	}
	if !fullModes.ProgramInvocation(t.Context(), "sed", "-i", "-f", "rules.sed", "file.txt") {
		t.Fatal("sed -i -f fixes in-place mode and should be admitted when -i is admitted")
	}
	if fullModes.ProgramMode("sed", "unknown-mode") {
		t.Fatal("unknown mode on full table must still fail closed")
	}
}

func TestProgramInvocationReflectsReadOnlyPythonAdmission(t *testing.T) {
	readOnly := Offered([]string{"command"}).WithProgramTable(NewProgramTable(
		map[string]bool{"pytest": true, "markdown-it": true},
		map[string]map[string]bool{"pytest": {"read-only": true}, "markdown-it": {"default": true}},
	))
	ctx := t.Context()
	if !readOnly.ProgramInvocation(ctx, "pytest", "-q", "tests") {
		t.Fatal("pytest invocation did not select its admitted read-only mode")
	}
	if !readOnly.ProgramInvocation(ctx, "markdown-it", "README.md") {
		t.Fatal("markdown-it invocation did not select its admitted read effect")
	}
	if readOnly.ProgramMode("pytest", "default") ||
		readOnly.ProgramInvocation(ctx, "pytest", "--not-a-version-1-option") {
		t.Fatal("read-only availability admitted a writable mode or unsupported invocation")
	}
	for _, command := range []string{"python", "python3"} {
		if readOnly.ProgramInvocation(ctx, command, "-c", "print(42)") {
			t.Errorf("bare interpreter %s was admitted as a portable command", command)
		}
	}
}

func TestRequestRecordRelationChecksAuthorityPrerequisitesAndRoot(t *testing.T) {
	basePrograms := NewProgramTable(
		map[string]bool{"sqlite3": true},
		map[string]map[string]bool{"sqlite3": {"query": true}},
	)
	bothRoots := map[string]bool{"root-a": true, "root-b": true}
	onlyRootB := map[string]bool{"root-b": true}

	// Missing record-relation authority fails closed even when sqlite3 query is offered.
	unbound := Offered([]string{"command"}).WithProgramTable(basePrograms)
	if unbound.RecordRelation("messages", "", bothRoots) {
		t.Fatal("unbound record-relation authority must fail closed even with sqlite3 offered")
	}

	full := Offered([]string{"command"}).WithProgramTable(
		basePrograms.WithRecordRelations(func(string, string) bool { return true }),
	)

	// Session relation (empty rootID) allowed when bound authority permits it.
	if !full.RecordRelation("messages", "", nil) || !full.RecordRelation("messages", "", bothRoots) {
		t.Fatal("messages should be allowed when sqlite3 query and relation authority are bound")
	}
	// Specific root identity: losing root-a while retaining root-b MUST deny recovery.
	if !full.RecordRelation("scan_findings", "root-a", bothRoots) {
		t.Fatal("scan_findings on root-a should be allowed when root-a is visible")
	}
	if full.RecordRelation("scan_findings", "root-a", onlyRootB) {
		t.Fatal("losing root-a while retaining root-b must deny recovery for root-a")
	}
	if full.RecordRelation("scan_findings", "root-a", nil) {
		t.Fatal("scan_findings on root-a must be denied when no roots are visible")
	}

	// Kind/relation denial from the bound authority denies recovery even with sqlite3 offered.
	deniedSession := Offered([]string{"command"}).WithProgramTable(
		basePrograms.WithRecordRelations(func(rel, _ string) bool { return rel != "messages" }),
	)
	if deniedSession.RecordRelation("messages", "", bothRoots) {
		t.Fatal("bound authority denial must withhold messages even with sqlite3 offered")
	}
	if !deniedSession.RecordRelation("scan_findings", "root-a", bothRoots) {
		t.Fatal("bound authority should still allow permitted relation on visible root")
	}

	// Without command offered, every relation is denied even with bound authority.
	noCommand := Offered([]string{"read_file"}).WithProgramTable(
		basePrograms.WithRecordRelations(func(string, string) bool { return true }),
	)
	if noCommand.RecordRelation("messages", "", bothRoots) {
		t.Fatal("messages must be denied when command tool is not offered")
	}

	// Without sqlite3 query mode, every relation is denied even with command and bound authority.
	noSQLite := Offered([]string{"command"}).WithProgramTable(
		NewProgramTable(nil, nil).WithRecordRelations(func(string, string) bool { return true }),
	)
	if noSQLite.RecordRelation("messages", "", bothRoots) {
		t.Fatal("messages must be denied when sqlite3 query is not offered")
	}
}
