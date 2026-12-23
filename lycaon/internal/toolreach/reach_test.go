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
	plan := toolsurface.Compile([]string{LoaderTool}, []string{"ask_user", "command", "python"})
	projected := map[string]map[string]any{
		LoaderTool: {"properties": map[string]any{
			"need": map[string]any{"type": "string", "enum": []string{"python"}},
		}},
	}
	request := Freeze([]string{LoaderTool}, plan).WithSchemas(projected)
	for _, tool := range []string{"ask_user", "command", "python"} {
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
	if got := call.Text().String(); got != want {
		t.Fatalf("text = %s", got)
	}
}

func TestAcceptsFieldAndSequenceRequireAuthoritativeSchemasAndValidateEmptyMaps(t *testing.T) {
	plan := toolsurface.Compile([]string{LoaderTool}, []string{"command", "ask_user"})
	missingSchemaCallable := Offered([]string{"command", "ask_user"})
	if missingSchemaCallable.AcceptsField("command", "capability_request.process_control") {
		t.Fatal("missing schema map on callable tool must fail closed")
	}
	if missingSchemaCallable.AcceptsEnumValue("ask_user", "response_type", "secret") {
		t.Fatal("missing schema map on callable enum check must fail closed")
	}

	missingSchemaLoadable := Freeze([]string{LoaderTool}, plan)
	if missingSchemaLoadable.AcceptsField("command", "capability_request.process_control") {
		t.Fatal("loadable tool without projected schema must fail closed")
	}
	seq, ok := missingSchemaLoadable.Sequence(t.Context(), Call{
		Tool: "ask_user", Partial: true, Args: map[string]any{"response_type": "secret"},
	})
	if !ok || !reflect.DeepEqual(seq, []Call{Load("ask_user")}) {
		t.Fatalf("loadable tool without schema must retain loader only: %#v, %v", seq, ok)
	}

	narrowSchemas := map[string]map[string]any{
		"command": {
			"properties": map[string]any{
				"command": map[string]any{"type": "string"},
			},
		},
		"ask_user": {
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
		Tool: "ask_user", Partial: true, Args: map[string]any{"response_type": "secret"},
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

func TestReaderCapabilityDerivesFromCatalogAndSeparatesOutputFromScratch(t *testing.T) {
	// Absent and deferred readers reach neither output nor scratch files.
	if (Request{}).CanReadOutputFile() || (Request{}).CanReadScratchFile() {
		t.Fatal("unknown request must not read output or scratch files")
	}
	deferred := Freeze([]string{LoaderTool}, toolsurface.Compile([]string{LoaderTool}, []string{ProgramTool, "python"})).
		WithPrograms(func(name string) bool { return name == "cat" })
	if deferred.CommandReadsFiles() || deferred.CanReadOutputFile() || deferred.CanReadScratchFile() {
		t.Fatal("deferred command/python must not satisfy immediate reader capability")
	}

	// Callable command with only hash/type-only, metadata-only, directory-walk,
	// non-reader, or mutating modes fails closed (cannot recover saved file content).
	for _, tc := range []struct {
		name string
		req  Request
	}{
		{"hash-only-sha256sum", Offered([]string{ProgramTool}).WithPrograms(func(name string) bool { return name == "sha256sum" })},
		{"type-only-file", Offered([]string{ProgramTool}).WithPrograms(func(name string) bool { return name == "file" })},
		{"pure-non-reader", Offered([]string{ProgramTool}).WithPrograms(func(name string) bool { return name == "echo" || name == "pwd" })},
		{"metadata-only", Offered([]string{ProgramTool}).WithPrograms(func(name string) bool { return name == "ls" || name == "stat" || name == "wc" })},
		{"directory-walk", Offered([]string{ProgramTool}).WithPrograms(func(name string) bool { return name == "find" || name == "tree" })},
		{"yq-mutate-only", Offered([]string{ProgramTool}).WithProgramTable(NewProgramTable(
			map[string]bool{"yq": true},
			map[string]map[string]bool{"yq": {"-i": true}},
		))},
		{"sed-mutate-only", Offered([]string{ProgramTool}).WithProgramTable(NewProgramTable(
			map[string]bool{"sed": true},
			map[string]map[string]bool{"sed": {"-i": true}},
		))},
	} {
		if tc.req.CommandReadsFiles() || tc.req.CanReadOutputFile() || tc.req.CanReadScratchFile() {
			t.Fatalf("%s: must not satisfy file-content reader capability", tc.name)
		}
	}

	// Catalog modes that deliver file content (cat, nl, jq, yq query, rg, sed
	// stream script) and python satisfy both output and scratch.
	for _, tc := range []struct {
		name string
		req  Request
	}{
		{"cat", Offered([]string{ProgramTool}).WithPrograms(func(n string) bool { return n == "cat" })},
		{"nl", Offered([]string{ProgramTool}).WithPrograms(func(n string) bool { return n == "nl" })},
		{"jq", Offered([]string{ProgramTool}).WithPrograms(func(n string) bool { return n == "jq" })},
		{"rg", Offered([]string{ProgramTool}).WithPrograms(func(n string) bool { return n == "rg" })},
		{"yq-query", Offered([]string{ProgramTool}).WithProgramTable(NewProgramTable(
			map[string]bool{"yq": true},
			map[string]map[string]bool{"yq": {"query": true}},
		))},
		{"sed-stream", Offered([]string{ProgramTool}).WithProgramTable(NewProgramTable(
			map[string]bool{"sed": true},
			map[string]map[string]bool{"sed": {"stream-script": true}},
		))},
		{"python", Offered([]string{"python"})},
	} {
		if !tc.req.CanReadOutputFile() || !tc.req.CanReadScratchFile() {
			t.Fatalf("%s: expected both CanReadOutputFile and CanReadScratchFile to be true", tc.name)
		}
	}

	// The catalog answers for an operation that runs through command; an
	// extension tool with the same name does not.
	extension := Offered([]string{"read", "grep", "wait"})
	if extension.CanReadOutputFile() || extension.CanCall("read") || extension.CanCall("grep") || !extension.CanCall("wait") {
		t.Fatalf("extension tools answered for command operations: output=%t read=%t grep=%t wait=%t",
			extension.CanReadOutputFile(), extension.CanCall("read"), extension.CanCall("grep"), extension.CanCall("wait"))
	}
	command := Offered([]string{ProgramTool}).WithPrograms(func(n string) bool { return n == "sed" || n == "grep" })
	if !command.CanCall("read") || !command.CanCall("grep") || command.CanCall("list_dir") {
		t.Fatalf("command operations: read=%t grep=%t list_dir=%t, want true/true/false",
			command.CanCall("read"), command.CanCall("grep"), command.CanCall("list_dir"))
	}

	// Callable python or command with unavailable/restricted session roots MUST NOT
	// claim read access; restrictions survive value copy and context round-trip.
	restrictedBoth := Offered([]string{"python", ProgramTool}).
		WithPrograms(func(n string) bool { return n == "cat" }).
		WithSessionAreas(false, false)
	if restrictedBoth.CanReadOutputFile() || restrictedBoth.CanReadScratchFile() {
		t.Fatalf("restricted areas: CanReadOutputFile=%t CanReadScratchFile=%t, want false/false",
			restrictedBoth.CanReadOutputFile(), restrictedBoth.CanReadScratchFile())
	}
	outputOnly := Offered([]string{"python"}).WithSessionAreas(true, false)
	restored := FromContext(WithRequest(t.Context(), outputOnly))
	if !restored.CanReadOutputFile() || restored.CanReadScratchFile() {
		t.Fatalf("restored output-only areas: CanReadOutputFile=%t CanReadScratchFile=%t, want true/false",
			restored.CanReadOutputFile(), restored.CanReadScratchFile())
	}
	scratchOnly := Offered([]string{"python"}).WithSessionAreas(false, true)
	if scratchOnly.CanReadOutputFile() || !scratchOnly.CanReadScratchFile() {
		t.Fatalf("scratch-only areas: CanReadOutputFile=%t CanReadScratchFile=%t, want false/true",
			scratchOnly.CanReadOutputFile(), scratchOnly.CanReadScratchFile())
	}
}
