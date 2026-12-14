package toolreach

import (
	"encoding/json"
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
	if got := call.Text(); got != want {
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

func TestSequenceValidatesRecallRecordViewAuthorityAndClosedParams(t *testing.T) {
	ctx := t.Context()
	fullRecallSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string"},
			"record": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"view":   map[string]any{"type": "string"},
					"params": map[string]any{"type": "object"},
				},
				"required":             []any{"view"},
				"additionalProperties": false,
			},
		},
		"additionalProperties": false,
	}
	schemas := map[string]map[string]any{
		"recall": fullRecallSchema,
		"other": {
			"type": "object",
			"properties": map[string]any{
				"params": map[string]any{"type": "object"},
			},
			"additionalProperties": false,
		},
	}

	validSourceCall := Call{
		Tool: "recall",
		Args: map[string]any{
			"record": map[string]any{
				"view":   "source.history",
				"params": map[string]any{"mode": "effects", "path": "a.go"},
			},
		},
	}

	// 1. Absent view authority fails closed even with generic recall + record schema.
	noViewAuth := Offered([]string{"recall", "other"}).WithSchemas(schemas)
	if _, ok := noViewAuth.Sequence(ctx, validSourceCall); ok {
		t.Fatal("recall record call admitted without explicit recall view authority")
	}

	// 2. Disallowed view is rejected; allowed view + valid closed params is admitted.
	onlyFindings := Offered([]string{"recall", "other"}).WithSchemas(schemas).
		WithRecallViews(map[string]bool{"shared.findings": true})
	if _, ok := onlyFindings.Sequence(ctx, validSourceCall); ok {
		t.Fatal("disallowed recall view source.history was admitted")
	}
	allowedSource := Offered([]string{"recall", "other"}).WithSchemas(schemas).
		WithRecallViews(map[string]bool{"source.history": true, "shared.findings": true})
	if _, ok := allowedSource.Sequence(ctx, validSourceCall); !ok {
		t.Fatal("authorized source.history call with valid closed params was rejected")
	}

	// 3. Projected narrowed record.view enum excludes disallowed views even if granted.
	narrowedRecallSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"record": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"view":   map[string]any{"type": "string", "enum": []any{"shared.findings"}},
					"params": map[string]any{"type": "object"},
				},
				"additionalProperties": false,
			},
		},
		"additionalProperties": false,
	}
	narrowedReq := Offered([]string{"recall"}).WithSchemas(map[string]map[string]any{"recall": narrowedRecallSchema}).
		WithRecallViews(map[string]bool{"source.history": true, "shared.findings": true})
	if _, ok := narrowedReq.Sequence(ctx, validSourceCall); ok {
		t.Fatal("projected record.view enum excluding source.history was bypassed")
	}

	// 4. Wrong parameter name, invalid enum value, wrong scalar type, and out-of-range bounds are rejected.
	allowedAll := Offered([]string{"recall", "other"}).WithSchemas(schemas).
		WithRecallViews(map[string]bool{"source.history": true, "shared.findings": true, "held.call": true, "workflow.review": true})
	for name, args := range map[string]map[string]any{
		"unknown_param": {
			"record": map[string]any{"view": "source.history", "params": map[string]any{"bogus_key": "x"}},
		},
		"invalid_mode_enum": {
			"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "bogus_mode"}},
		},
		"array_for_string_param": {
			"record": map[string]any{"view": "source.history", "params": map[string]any{"path": []any{"a.go"}}},
		},
		"string_for_int_param": {
			"record": map[string]any{"view": "shared.findings", "params": map[string]any{"finding_id": "not-an-int"}},
		},
		"held_wait_ms_above_max": {
			"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": "h1", "wait_ms": 30001}},
		},
		"source_limit_zero": {
			"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "effects", "limit": 0}},
		},
		"empty_handle_minlength": {
			"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": ""}},
		},
	} {
		if _, ok := allowedAll.Sequence(ctx, Call{Tool: "recall", Args: args}); ok {
			t.Errorf("%s: invalid recall record params were wrongly admitted", name)
		}
	}

	// 4b. Integral exponent json.Number values agree with the registry validator.
	validExpCall := Call{
		Tool: "recall",
		Args: map[string]any{"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "effects", "limit": json.Number("1e2")}}},
	}
	if _, ok := allowedAll.Sequence(ctx, validExpCall); !ok {
		t.Fatal("valid integral exponent limit=1e2 should be admitted")
	}
	overExpCall := Call{
		Tool: "recall",
		Args: map[string]any{"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "effects", "limit": json.Number("1e5")}}},
	}
	if _, ok := allowedAll.Sequence(ctx, overExpCall); ok {
		t.Fatal("out-of-range integral exponent limit=1e5 must be rejected")
	}

	// 5. Complete vs partial calls: missing required param is rejected when Complete=true
	// and admitted when Complete=false (partial suggestion).
	partialHeld := Call{Tool: "recall", Args: map[string]any{"record": map[string]any{"view": "held.call"}}, Complete: false}
	completeHeld := Call{Tool: "recall", Args: map[string]any{"record": map[string]any{"view": "held.call"}}, Complete: true}
	if _, ok := allowedAll.Sequence(ctx, partialHeld); !ok {
		t.Fatal("partial held.call suggestion without handle should be admitted")
	}
	if _, ok := allowedAll.Sequence(ctx, completeHeld); ok {
		t.Fatal("complete held.call missing required handle must be rejected")
	}

	// 6. Callable or Loadable recall with NO schema and NO grants still fails closed.
	callableNoSchema := Offered([]string{"recall"})
	if _, ok := callableNoSchema.Sequence(ctx, validSourceCall); ok {
		t.Fatal("callable recall with no schema and no grants must fail closed")
	}
	loadableNoSchema := Freeze([]string{LoaderTool}, toolsurface.Compile([]string{LoaderTool}, []string{"recall"}))
	if _, ok := loadableNoSchema.Sequence(ctx, validSourceCall); ok {
		t.Fatal("loadable recall with no schema and no grants must not promise denied view")
	}

	// 7. Unrelated tool undeclared open-object child remains rejected strictly.
	if _, ok := allowedSource.Sequence(ctx, Call{
		Tool: "other",
		Args: map[string]any{"params": map[string]any{"undeclared": "x"}},
	}); ok {
		t.Fatal("unrelated tool undeclared child under open object must remain rejected")
	}
}
