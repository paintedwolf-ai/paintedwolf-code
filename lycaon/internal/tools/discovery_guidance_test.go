package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDiscoveryGuidanceFollowsAvailableContinuation(t *testing.T) {
	wireFixtureGuidanceRenderer(t)
	entries := make([]turnload.DiscoveryEntry, 20)
	for i := range entries {
		entries[i] = turnload.DiscoveryEntry{Name: fmt.Sprintf("skill_%02d", i), Description: strings.Repeat("界", turnload.CardMaxRunes)}
	}
	first, err := DiscoveryPage(t.Context(), ToolContext{}, "skills", "review code", "", "ranking_unavailable", turnload.RankingDisabled, entries)
	testutil.FailErr(t, "discover first page", err)
	if first.NextNeed == "" || !strings.Contains(first.Instruction, "next_need unchanged") || !strings.Contains(first.Instruction, "same catalog") {
		t.Fatalf("first page guidance: %+v", first)
	}
	need, cursor, err := turnload.ParseDiscoveryNeed(first.NextNeed)
	testutil.FailErr(t, "parse page cursor", err)
	last, err := DiscoveryPage(t.Context(), ToolContext{}, "skills", need, cursor, "catalog", "", entries)
	testutil.FailErr(t, "discover final page", err)
	if last.NextNeed != "" || strings.Contains(last.Instruction, "next_need") || !strings.Contains(last.Instruction, "final catalog page") {
		t.Fatalf("final page guidance: %+v", last)
	}
	empty, err := DiscoveryPage(t.Context(), ToolContext{}, "skills", need, "", "catalog", "", nil)
	testutil.FailErr(t, "discover empty catalog", err)
	if empty.NextNeed != "" || strings.Contains(empty.Instruction, "Load") || !strings.Contains(empty.Instruction, "No entries") {
		t.Fatalf("empty catalog guidance: %+v", empty)
	}
}

func TestDiscoveryRenderingPreservesCancellation(t *testing.T) {
	wireFixtureGuidanceRenderer(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := DiscoveryPage(ctx, ToolContext{}, "skills", "review", "", "catalog", "", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("render cancellation = %v", err)
	}
}

func TestRecoveryFormFactsSupplyIdentifiersAndQuotedCallsAcrossLoadingStates(t *testing.T) {
	allFactRefs := []string{
		"paintedwolf.command_loader_call",
		"paintedwolf.uncompressed_reader_call",
		"paintedwolf.admitted_process_capability_fields",
		"paintedwolf.command_loadable_without_schema",
		"paintedwolf.admitted_stream_edit_forms",
		"paintedwolf.stream_edit_forms_loadable_without_schema",
		"paintedwolf.admitted_archive_forms",
		"paintedwolf.archive_unzip_stream_call",
		"paintedwolf.archive_tar_list_call",
		"paintedwolf.archive_tar_extract_call",
		"paintedwolf.archive_forms_loadable_without_schema",
		"paintedwolf.admitted_mutation_forms",
		"paintedwolf.mutation_forms_loadable_without_schema",
		"paintedwolf.admitted_secret_config_forms",
		"paintedwolf.secret_yq_edit_call",
		"paintedwolf.secret_external_command_admitted",
		"paintedwolf.secret_forms_loadable_without_schema",
		"paintedwolf.admitted_file_read_forms",
		"paintedwolf.file_read_forms_loadable_without_schema",
		"paintedwolf.admitted_raw_read_forms",
		"paintedwolf.raw_read_forms_loadable_without_schema",
		"paintedwolf.admitted_large_read_forms",
		"paintedwolf.large_read_forms_loadable_without_schema",
		"paintedwolf.admitted_read_addressing_forms",
		"paintedwolf.read_symbol_call",
		"paintedwolf.read_range_call",
		"paintedwolf.read_window_calls",
		"paintedwolf.read_addressing_forms_loadable_without_schema",
		"paintedwolf.command_yq_edit_reachable",
		"paintedwolf.command_git_config_reachable",
		"paintedwolf.syntax_override_offered",
		"paintedwolf.command_sed_reachable",
		"paintedwolf.command_grep_reachable",
	}

	assemble := func(req toolreach.Request) map[string]any {
		gc := oar.NewGuardContext()
		RegisterRecoveryFacts(toolreach.WithRequest(t.Context(), req), gc)
		testutil.FailErr(t, "AssembleFacts", oar.AssembleFacts(gc, allFactRefs))
		act, err := oar.ProjectActivation(gc)
		testutil.FailErr(t, "ProjectActivation", err)
		out := make(map[string]any, len(allFactRefs))
		for _, ref := range allFactRefs {
			out[oar.BareFactName(ref)] = act[ref]
		}
		return out
	}

	callableReq := toolreach.Offered([]string{"command"}).
		WithPrograms(func(name string) bool {
			return name == "external" || name == "sed" || name == "awk" || name == "unzip" || name == "tar" ||
				name == "rg" || name == "head" || name == "git config" ||
				name == "wc" || name == "tee" || name == "find" || name == "grep" || name == "cat"
		}).
		WithSchemas(map[string]map[string]any{
			"command": {
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
					"capability_request": map[string]any{
						"properties": map[string]any{"process_control": map[string]any{"type": "object"}},
					},
				},
			},
		})
	gotCallable := assemble(callableReq)
	if gotCallable["command_loader_call"] != "" || gotCallable["uncompressed_reader_call"] != "" {
		t.Fatalf("callable loader/reader = %v / %v", gotCallable["command_loader_call"], gotCallable["uncompressed_reader_call"])
	}
	if !slices.Equal(gotCallable["admitted_process_capability_fields"].([]string), []string{"capability_request.process_control"}) {
		t.Fatalf("admitted_process_capability_fields = %v", gotCallable["admitted_process_capability_fields"])
	}
	if !slices.Equal(gotCallable["admitted_stream_edit_forms"].([]string), []string{"sed", "awk"}) {
		t.Fatalf("admitted_stream_edit_forms = %v", gotCallable["admitted_stream_edit_forms"])
	}
	// A program known only by name is not known to write in place.
	if len(gotCallable["admitted_secret_config_forms"].([]string)) != 0 || gotCallable["secret_yq_edit_call"] != "" ||
		gotCallable["command_yq_edit_reachable"] != false || gotCallable["secret_external_command_admitted"] != true {
		t.Fatalf("secret facts without write modes = %+v", gotCallable)
	}
	gotWriting := assemble(callableReq.WithProgramTable(toolreach.NewProgramTable(
		map[string]bool{"sed": true, "yq": true}, map[string]map[string]bool{"sed": {"-i": true}, "yq": {"-i": true}})))
	if !slices.Equal(gotWriting["admitted_secret_config_forms"].([]string), []string{"sed -i 's/OLD/KEY=<reference>/' FILE"}) ||
		gotWriting["secret_yq_edit_call"] != "yq -i --arg value '<reference>' '.key = $value' FILE" ||
		gotWriting["command_yq_edit_reachable"] != true || gotWriting["secret_external_command_admitted"] != false {
		t.Fatalf("secret facts with write modes = %+v", gotWriting)
	}
	if gotCallable["archive_unzip_stream_call"] != "unzip -p ARCHIVE.zip MEMBER" ||
		gotCallable["archive_tar_list_call"] != "tar -t -f ARCHIVE.tar" ||
		gotCallable["archive_tar_extract_call"] != "" ||
		gotCallable["archive_forms_loadable_without_schema"] != false {
		t.Fatalf("archive calls = %v / %v / %v / %v", gotCallable["archive_unzip_stream_call"], gotCallable["archive_tar_list_call"], gotCallable["archive_tar_extract_call"], gotCallable["archive_forms_loadable_without_schema"])
	}

	loadableNoSchemaReq := toolreach.Freeze([]string{"request_tools"}, toolsurface.Compile([]string{"request_tools"}, []string{"command"})).
		WithPrograms(func(name string) bool { return name == "external" || name == "rg" || name == "unzip" })
	gotLoaderOnly := assemble(loadableNoSchemaReq)
	if gotLoaderOnly["command_loader_call"] != "`request_tools(need=\"command\")`" ||
		gotLoaderOnly["command_loadable_without_schema"] != true ||
		gotLoaderOnly["archive_forms_loadable_without_schema"] != true ||
		gotLoaderOnly["read_addressing_forms_loadable_without_schema"] != true ||
		gotLoaderOnly["archive_unzip_stream_call"] != "" ||
		gotLoaderOnly["read_symbol_call"] != "" ||
		gotLoaderOnly["secret_external_command_admitted"] != false {
		t.Fatalf("loader-only facts leaked concrete argv or dropped loader: %+v", gotLoaderOnly)
	}

	loadableOmittedFieldReq := toolreach.Freeze([]string{"request_tools", "read"}, toolsurface.Compile([]string{"request_tools", "read"}, []string{"command"})).
		WithPrograms(func(name string) bool { return name == "unzip" || name == "rg" }).
		WithSchemas(map[string]map[string]any{
			"command": {"properties": map[string]any{"cwd": map[string]any{"type": "string"}}},
			"read":    {"properties": map[string]any{"path": map[string]any{"type": "string"}}},
		})
	gotOmitted := assemble(loadableOmittedFieldReq)
	if gotOmitted["command_loader_call"] != "`request_tools(need=\"command\")`" ||
		gotOmitted["archive_forms_loadable_without_schema"] != false ||
		len(gotOmitted["admitted_archive_forms"].([]string)) != 0 ||
		gotOmitted["archive_unzip_stream_call"] != "" ||
		gotOmitted["uncompressed_reader_call"] != "`read(…)`" {
		t.Fatalf("omitted-command-field facts = %+v", gotOmitted)
	}

	absentReq := toolreach.Freeze([]string{"read"}, toolsurface.Compile([]string{"read"}, []string{"command"})).
		WithPrograms(func(string) bool { return true })
	gotAbsent := assemble(absentReq)
	if gotAbsent["command_loader_call"] != "" || len(gotAbsent["admitted_read_addressing_forms"].([]string)) != 0 || gotAbsent["read_symbol_call"] != "" || gotAbsent["uncompressed_reader_call"] != "" {
		t.Fatalf("absent-loader facts = %+v", gotAbsent)
	}
}

func TestRegisterRecoveryFactsTaskAndSurfaceSnapshotHandles(t *testing.T) {
	refs := []string{"paintedwolf.task_callable", "paintedwolf.surface_snapshot_handles"}
	eval := func(req toolreach.Request, turnTools []string) map[string]any {
		gc := oar.NewGuardContext()
		gc.Session.TurnTools = turnTools
		RegisterRecoveryFacts(toolreach.WithRequest(t.Context(), req), gc)
		testutil.FailErr(t, "AssembleFacts", oar.AssembleFacts(gc, refs))
		act, err := oar.ProjectActivation(gc)
		testutil.FailErr(t, "ProjectActivation", err)
		return map[string]any{
			"task_callable":            act["paintedwolf.task_callable"],
			"surface_snapshot_handles": act["paintedwolf.surface_snapshot_handles"],
		}
	}
	for _, tc := range []struct {
		name      string
		req       toolreach.Request
		turnTools []string
		task      bool
		handles   []string
	}{
		{"none", toolreach.Offered([]string{"recall"}), nil, false, []string{}},
		{"page and task", toolreach.Offered([]string{"capture_page", "task"}), nil, true, []string{"page#"}},
		{"turn tools are not reach", toolreach.Offered([]string{"capture_page", "terminal_open"}), []string{"task"}, false, []string{"page#", "terminal_session#"}},
		{"all kinds", toolreach.Offered([]string{"capture_page", "command", "terminal_open"}).
			WithPrograms(func(name string) bool { return name == "external" }), nil, false, []string{"page#", "tui#", "terminal_session#"}},
	} {
		got := eval(tc.req, tc.turnTools)
		if got["task_callable"] != tc.task || !slices.Equal(got["surface_snapshot_handles"].([]string), tc.handles) {
			t.Errorf("%s: facts = %+v, want task_callable=%t handles=%v", tc.name, got, tc.task, tc.handles)
		}
	}
}

func TestRegisterRecoveryFactsAskUserSecretFollowsModeAndSchema(t *testing.T) {
	secretSchema := map[string]any{"type": "object", "properties": map[string]any{
		"response_type": map[string]any{"type": "string", "enum": []any{"text", "secret"}},
		"secret":        map[string]any{"type": "object"},
	}}
	textOnly := map[string]any{"type": "object", "properties": map[string]any{
		"response_type": map[string]any{"type": "string"},
		"secret":        map[string]any{"type": "object"},
	}}
	for _, tc := range []struct {
		name   string
		mode   string
		schema map[string]any
		want   bool
	}{
		{"agent mode secret enum", string(api.SessionModeAgent), secretSchema, true},
		{"ask mode", string(api.SessionModeAsk), secretSchema, false},
		{"unconstrained response type", string(api.SessionModeAgent), textOnly, false},
	} {
		gc := oar.NewGuardContext()
		gc.Session.SessionMode = tc.mode
		req := toolreach.Offered([]string{"ask_user"}).WithSchemas(map[string]map[string]any{"ask_user": tc.schema})
		RegisterRecoveryFacts(toolreach.WithRequest(t.Context(), req), gc)
		testutil.FailErr(t, "AssembleFacts", oar.AssembleFacts(gc, []string{"paintedwolf.ask_user_secret_allowed"}))
		act, err := oar.ProjectActivation(gc)
		testutil.FailErr(t, "ProjectActivation", err)
		if got := act["paintedwolf.ask_user_secret_allowed"]; got != tc.want {
			t.Errorf("%s: ask_user_secret_allowed = %v, want %t", tc.name, got, tc.want)
		}
	}
}
