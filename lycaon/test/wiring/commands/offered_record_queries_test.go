package commands

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var recordsQueryInText = regexp.MustCompile(`sqlite3 -readonly (?:\{\{ (?:session|coordination)_records \}\}|"\$db/records\.db") "([^"]+)"`)

// queriesInTexts is every query of the session records that a shipped text spells
// out, in both states of each condition inside it.
func queriesInTexts(t *testing.T, text string) []string {
	t.Helper()
	var out []string
	for _, match := range recordsQueryInText.FindAllStringSubmatch(text, -1) {
		template, err := pongoplain.Compile(match[1])
		testutil.FailErr(t, "parse "+match[1], err)
		for _, facts := range []map[string]any{
			{"message_id": "m1", "shown_chars": 10, "sibling_notes_after": 0, "commands_omitted_since": "2026-01-01T00:00:00Z", "through_ord": 9, "worker_result": map[string]any{}},
			{
				"message_id": "m1", "shown_chars": 10, "sibling_notes_after": 0, "commands_omitted_since": "2026-01-01T00:00:00Z", "omitted_from_ord": 1, "omitted_through_ord": 9,
				"worker_result": map[string]any{"leg_id": "leg-1"},
			},
		} {
			query, err := pongoplain.Execute(t.Context(), template, facts)
			testutil.FailErr(t, "render "+match[1], err)
			out = append(out, query)
		}
	}
	return out
}

// queriesInSteps is every query that the host builds for a record its next steps name.
func queriesInSteps(t *testing.T, steps any) []string {
	t.Helper()
	var out []string
	switch node := steps.(type) {
	case []any:
		for _, item := range node {
			out = append(out, queriesInSteps(t, item)...)
		}
	case map[string]any:
		if record, ok := node["record"].(string); ok {
			where := map[string]string{}
			named, _ := node["where"].(map[string]any)
			for column, value := range named {
				where[column] = fmt.Sprint(value)
			}
			query := schema.RecordRead(recordrelations.Name(record), where)
			if query == "" {
				t.Fatalf("no query reads %s by %v", record, where)
			}
			out = append(out, query)
		}
		for _, item := range node {
			out = append(out, queriesInSteps(t, item)...)
		}
	}
	return out
}

// Every query of the session records that a shipped text offers, and every example a
// refusal gives, is answered by the records of a chat whose worker has a result under
// the same handle as the chat itself. The lines of that handle come with the session
// of each, the chat's own first.
func TestTheRecordsAnswerEveryQueryTheTextsOffer(t *testing.T) {
	offered := map[string]bool{}
	packs := os.DirFS(filepath.Join(configlayout.FindModuleRoot(), "config", "packs"))
	testutil.FailErr(t, "read packs", fs.WalkDir(packs, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		steps := strings.Contains(path, "/host/next-steps/")
		if !steps && filepath.Ext(path) != ".md" {
			return nil
		}
		raw, err := fs.ReadFile(packs, path)
		if err != nil {
			return err
		}
		queries := queriesInTexts(t, string(raw))
		if steps {
			var document map[string]any
			if err := config.DecodeYAML(raw, &document); err != nil {
				return err
			}
			queries = append(queries, queriesInSteps(t, document)...)
		}
		for _, query := range queries {
			offered[query] = true
		}
		return nil
	}))
	for _, relation := range recordrelations.All() {
		if relation.Database == recordrelations.RecordsDatabase && len(relation.Requires) > 0 {
			offered[relation.Example()] = true
		}
	}
	lines := schema.RecordRead(recordrelations.ObservationLines, map[string]string{"handle_id": "HANDLE"})
	if !offered[lines] {
		t.Fatalf("no text offers %s, so the lines of a handle are not covered", lines)
	}

	queries := slices.Sorted(maps.Keys(offered))
	var program strings.Builder
	for i, query := range queries {
		fmt.Fprintf(&program, "echo '== %d'\nsqlite3 -readonly \"$db/records.db\" \"%s\" | head -40\n", i, query)
	}
	program.WriteString("echo '== end'\n")

	model := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Program finished."}}}
	s := newProgramHost(t).withClient(t, llm.NewMockProvider(model), wire.CreateSessionRequest{}, "")
	s.coordinates(t)
	s.h.SeedProgress(t, t.Context(), s.session)
	s.helper(t, true)
	worker := "child-" + s.session
	handles := map[string]string{}
	for session, body := range map[string]string{s.session: "the chat read this", worker: "the worker read this"} {
		handle, content, err := s.h.Store.Evidence.CommitEvidenceToolOutput(t.Context(), session, s.dir, "read", map[string]any{"path": "notes.txt"}, evidence.ToolOutput{Body: body}, "", nil)
		testutil.FailErr(t, "record a result", err)
		testutil.FailErr(t, "append the result", s.h.Store.Transcript.AppendMessages(t.Context(), session, wire.Message{
			ID: uuid.NewString(), Role: wire.MessageRoleTool, Origin: wire.MessageOriginTool, Content: content, EvidenceHandles: []string{handle},
			ToolResult: &wire.ToolResult{Tool: "read", ToolCallID: uuid.NewString(), Content: content, Outcome: wire.ToolResultOutcomeCompleted},
		}))
		handles[session] = handle
	}
	if handles[s.session] != handles[worker] {
		t.Fatalf("the chat and its worker number their results %v, want one handle", handles)
	}
	bound := strings.NewReplacer("HANDLE", handles[s.session], "SESSION", worker).Replace(program.String())
	model.Responses[0].ToolCalls = []llm.MockToolCall{{ID: "program-1", Name: toolcontract.ToolCommand, Args: map[string]any{"command": bound}}}
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))

	result := s.toolText(t)
	if !strings.Contains(result, "== end") {
		t.Fatalf("a query that our texts offer stopped the program:\n%s", result)
	}
	at := slices.Index(queries, lines)
	_, answer, _ := strings.Cut(result, fmt.Sprintf("== %d\\n", at))
	answer, _, _ = strings.Cut(answer, "==")
	own, others := strings.Index(answer, "the chat read this"), strings.Index(answer, "the worker read this")
	if own < 0 || others < own || !strings.Contains(answer, s.session+"|") || !strings.Contains(answer, worker+"|") {
		t.Errorf("the lines of one handle in two sessions = %q, want the chat's own and then the worker's, each with its session", answer)
	}
}
