package settings

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestVerifyStoreProjectOverlay(t *testing.T) {
	dir := t.TempDir()
	s := &VerifyStore{}

	if got := s.VerifyTestCommand(dir); got != "" {
		t.Fatalf("undeclared = %q want empty", got)
	}

	if err := s.PutProject(dir, VerifyConfig{Test: "  ./task check  "}); err != nil {
		t.Fatalf("PutProject: %v", err)
	}
	if got := s.VerifyTestCommand(dir); got != "./task check" {
		t.Fatalf("declared = %q want normalized ./task check", got)
	}
	// A fresh store reloads the persisted overlay.
	verifyPath := filepath.Join(dir, settingsoverlay.DirName(), "verify.yaml")
	if _, err := os.Stat(verifyPath); err != nil {
		t.Fatalf("verify.yaml not written: %v", err)
	}
	fresh := &VerifyStore{}
	if got := fresh.Get(llm.SettingsScopeProject, dir).Test; got != "./task check" {
		t.Fatalf("reload = %q want ./task check", got)
	}

	// Editing the file on disk updates the same store immediately.
	if err := os.WriteFile(verifyPath, []byte("test: go test ./...\n"), 0o600); err != nil {
		t.Fatalf("edit verify.yaml: %v", err)
	}
	if got := s.Get(llm.SettingsScopeProject, dir).Test; got != "go test ./..." {
		t.Fatalf("after edit = %q want go test ./...", got)
	}

	// Deleting the file on disk clears the project override on the same store.
	if err := os.Remove(verifyPath); err != nil {
		t.Fatalf("delete verify.yaml: %v", err)
	}
	if got := s.Get(llm.SettingsScopeProject, dir).Test; got != "" {
		t.Fatalf("after delete = %q want empty", got)
	}

	// Re-save, then break the file on disk: the same store reports the rejection
	// and refuses to overwrite the broken bytes.
	if err := s.PutProject(dir, VerifyConfig{Test: "./task check"}); err != nil {
		t.Fatalf("re-save PutProject: %v", err)
	}
	const broken = "test: [unterminated\n"
	if err := os.WriteFile(verifyPath, []byte(broken), 0o600); err != nil {
		t.Fatalf("break verify.yaml: %v", err)
	}
	if got := s.Get(llm.SettingsScopeProject, dir).Test; got != "" {
		t.Fatalf("after break = %q want empty", got)
	}
	if rej := s.ProjectRejected(dir); len(rej) == 0 {
		t.Fatalf("expected ProjectRejected after breaking verify.yaml")
	}
	if err := s.PutProject(dir, VerifyConfig{Test: "npm test"}); !errors.Is(err, ErrProjectSettingsNeedRepair) {
		t.Fatalf("PutProject on broken file err = %v want ErrProjectSettingsNeedRepair", err)
	}
	raw, err := os.ReadFile(verifyPath)
	if err != nil {
		t.Fatalf("read broken verify.yaml: %v", err)
	}
	if string(raw) != broken {
		t.Fatalf("refused PutProject modified bytes: got %q want %q", string(raw), broken)
	}
}

func seedDoc(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("seed %s: %v", name, err)
	}
}

func TestDetectVerifyCommandLLM(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	if err := engine.Register("guidance/utility/verify-detect-system.md", "Extract verify command"); err != nil {
		t.Fatalf("engine.Register: %v", err)
	}
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	dir := t.TempDir()
	seedDoc(t, dir, "README.md", "## Testing\nRun `./task check` before committing.\n")

	t.Run("proposes documented command", func(t *testing.T) {
		sum := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: `{"command":"./task check","source":"README.md"}`}
		cand, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{dir})
		if outcome != VerifyDetectFound || cand.Command != "./task check" || cand.Source != "README.md" {
			t.Fatalf("DetectVerifyCommandLLM = (%+v,%v) want ./task check from README.md", cand, outcome)
		}
	})

	// A valid no-command answer is cacheable.
	t.Run("model finds no command", func(t *testing.T) {
		sum := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: `{"command":""}`}
		cand, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{dir})
		if outcome != VerifyDetectNoCommand || cand.Command != "" {
			t.Fatalf("empty command = (%+v,%v) want a cacheable no-command answer", cand, outcome)
		}
	})

	t.Run("nil summarizer", func(t *testing.T) {
		if _, outcome := DetectVerifyCommandLLM(context.Background(), nil, []string{dir}); outcome.Ran() {
			t.Fatalf("nil summarizer must report unavailable, not an answer")
		}
	})

	// Summarizer failures stay uncached.
	t.Run("summarizer error", func(t *testing.T) {
		sum := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Err: errors.New("no provider")}
		if _, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{dir}); outcome.Ran() {
			t.Fatalf("errored summarizer must report unavailable, not an answer")
		}
	})

	t.Run("no docs short-circuits", func(t *testing.T) {
		// Empty documentation skips the summarizer.
		sum := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: `{"command":"./task check"}`}
		cand, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{t.TempDir()})
		// Empty documentation is a cacheable project result.
		if outcome != VerifyDetectNoCommand || cand.Command != "" {
			t.Fatalf("no docs = (%+v,%v) want a cacheable no-command answer", cand, outcome)
		}
	})

	t.Run("parses reply wrapped in prose", func(t *testing.T) {
		sum := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "Sure! Here you go:\n```json\n{\"command\":\"./task check\",\"source\":\"README.md\"}\n```"}
		cand, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{dir})
		if outcome != VerifyDetectFound || cand.Command != "./task check" || cand.Source != "README.md" {
			t.Fatalf("wrapped reply = (%+v,%v) want ./task check from README.md", cand, outcome)
		}
	})

	t.Run("rejects missing or null command as unavailable", func(t *testing.T) {
		for _, reply := range []string{`{}`, `{"command":null}`, `{"source":"README.md"}`} {
			sum := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: reply}
			if cand, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{dir}); outcome != VerifyDetectUnavailable {
				t.Fatalf("reply %s = (%+v,%v) want VerifyDetectUnavailable", reply, cand, outcome)
			}
		}
	})

	t.Run("ignores host-owned dismissed fields from model reply", func(t *testing.T) {
		sum := llmtest.Summarizer{
			Structured: compaction.SummaryFormatRequested,
			Text:       `{"command":"./task check","source":"README.md","dismissed":true,"dismissed_at":"2026-01-01T00:00:00Z"}`,
		}
		cand, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{dir})
		if outcome != VerifyDetectFound || cand.Dismissed || cand.DismissedAt != "" {
			t.Fatalf("dismissed fields leaked from model: (%+v,%v)", cand, outcome)
		}
	})

	t.Run("rejects invented command or unverified source", func(t *testing.T) {
		for _, reply := range []string{
			`{"command":"make test","source":"README.md"}`,
			`{"command":"./task check","source":"AGENTS.md"}`,
			`{"command":"make test","source":"AGENTS.md"}`,
		} {
			sum := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: reply}
			if cand, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{dir}); outcome != VerifyDetectUnavailable {
				t.Fatalf("invented reply %s = (%+v,%v) want VerifyDetectUnavailable", reply, cand, outcome)
			}
		}
	})

	t.Run("rejects partial command substrings", func(t *testing.T) {
		for _, reply := range []string{
			`{"command":"./task chec","source":"README.md"}`,
			`{"command":"task check","source":"README.md"}`,
		} {
			sum := llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: reply}
			if cand, outcome := DetectVerifyCommandLLM(context.Background(), sum, []string{dir}); outcome != VerifyDetectUnavailable {
				t.Fatalf("partial reply %s = (%+v,%v) want VerifyDetectUnavailable", reply, cand, outcome)
			}
		}
	})

	t.Run("passes AGENTS.md to summarizer and grounds commands from it", func(t *testing.T) {
		agentsDir := t.TempDir()
		seedDoc(t, agentsDir, "AGENTS.md", "## Verification\nRun `./task test:digest` before handoff.\n")
		rec := &recordingVerifySummarizer{reply: `{"command":"./task test:digest","source":"AGENTS.md"}`}
		cand, outcome := DetectVerifyCommandLLM(context.Background(), rec, []string{agentsDir})
		if rec.calls != 1 {
			t.Fatalf("summarizer calls = %d, want 1", rec.calls)
		}
		if !strings.Contains(rec.userPrompt, "AGENTS.md") || !strings.Contains(rec.userPrompt, "./task test:digest") {
			t.Fatalf("summarizer input missed AGENTS.md content: %q", rec.userPrompt)
		}
		if outcome != VerifyDetectFound || cand.Command != "./task test:digest" || cand.Source != "AGENTS.md" {
			t.Fatalf("DetectVerifyCommandLLM = (%+v,%v) want ./task test:digest from AGENTS.md", cand, outcome)
		}
	})
}

type recordingVerifySummarizer struct {
	calls      int
	userPrompt string
	reply      string
}

func (r *recordingVerifySummarizer) Summarize(_ context.Context, _, userPrompt string, _ int) (string, error) {
	r.calls++
	r.userPrompt = userPrompt
	return r.reply, nil
}

func TestDocContainsCommandWholeTokenBoundaries(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		cmd  string
		want bool
	}{
		{name: "backticked whole command", doc: "Run `./task check` before committing.", cmd: "./task check", want: true},
		{name: "prose with sentence period", doc: "Run go test.", cmd: "go test", want: true},
		{name: "second occurrence after hyphenated target", doc: "Use ./task check-fast or ./task check.", cmd: "./task check", want: true},
		{name: "whitespace normalized whole command", doc: "Run   ./task   check   now", cmd: "./task check", want: true},
		{name: "truncated suffix rejected", doc: "Run `./task check` before committing.", cmd: "./task chec", want: false},
		{name: "missing path prefix rejected", doc: "Run `./task check` before committing.", cmd: "task check", want: false},
		{name: "hyphenated target prefix rejected", doc: "Run `./task check-fast` locally.", cmd: "./task check", want: false},
		{name: "truncated ellipsis rejected", doc: "Run go test ./...", cmd: "go test ./..", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := docContainsCommand(tc.doc, tc.cmd); got != tc.want {
				t.Fatalf("docContainsCommand(%q, %q) = %t, want %t", tc.doc, tc.cmd, got, tc.want)
			}
		})
	}
}

func TestReadVerifyDetectDocsDedup(t *testing.T) {
	dir := t.TempDir()
	// Identical documents appear once.
	seedDoc(t, dir, "AGENTS.md", "shared policy body")
	seedDoc(t, dir, "README.md", "shared policy body")
	docs := formatVerifyDetectDocs(readVerifyDetectDocList([]string{dir}))
	if n := strings.Count(docs, "shared policy body"); n != 1 {
		t.Fatalf("duplicate doc content emitted %d times, want 1", n)
	}
}

func TestVerifyStoreProposalCache(t *testing.T) {
	stateDir := t.TempDir()
	path, detectPath := filepath.Join(stateDir, "verify.yaml"), filepath.Join(stateDir, "verify-detect.json")
	s, err := NewVerifyStoreAt(path, detectPath)
	if err != nil {
		t.Fatalf("NewVerifyStoreAt: %v", err)
	}
	const dir = "/tmp/project-a"

	if _, ok := s.ProposalFor(dir); ok {
		t.Fatalf("fresh store must have no proposal")
	}
	s.SetProposal(dir, VerifyDetectCandidate{Command: "./task check", Source: "README.md"})
	cand, ok := s.ProposalFor(dir)
	if !ok || cand.Command != "./task check" {
		t.Fatalf("ProposalFor = (%+v,%v) want ./task check", cand, ok)
	}

	// Reloads from disk on a fresh store (survives sidecar restart).
	fresh, err := NewVerifyStoreAt(path, detectPath)
	if err != nil {
		t.Fatalf("reload NewVerifyStoreAt: %v", err)
	}
	if cand, ok := fresh.ProposalFor(dir); !ok || cand.Command != "./task check" {
		t.Fatalf("reloaded proposal = (%+v,%v) want ./task check", cand, ok)
	}

	// Empty candidate is a valid "detected nothing" marker that suppresses re-detection.
	s.SetProposal(dir, VerifyDetectCandidate{})
	if cand, ok := s.ProposalFor(dir); !ok || cand.Command != "" {
		t.Fatalf("empty marker = (%+v,%v) want present+empty", cand, ok)
	}

	s.ClearProposal(dir)
	if _, ok := s.ProposalFor(dir); ok {
		t.Fatalf("ClearProposal left a proposal")
	}
}

func TestVerifyStoreDismissProposal(t *testing.T) {
	stateDir := t.TempDir()
	path, detectPath := filepath.Join(stateDir, "verify.yaml"), filepath.Join(stateDir, "verify-detect.json")
	s, err := NewVerifyStoreAt(path, detectPath)
	if err != nil {
		t.Fatalf("NewVerifyStoreAt: %v", err)
	}
	const dir = "/tmp/project-dismiss"
	s.SetProposal(dir, VerifyDetectCandidate{Command: "./task check", Source: "README.md"})

	s.DismissProposal(dir, "2026-07-06T00:00:00Z")
	cand, ok := s.ProposalFor(dir)
	if !ok || !cand.Dismissed || cand.DismissedAt == "" {
		t.Fatalf("after dismiss = (%+v,%v) want dismissed with timestamp", cand, ok)
	}
	// Dismissal silences the nudge but preserves detection.
	if cand.Command != "./task check" {
		t.Fatalf("dismiss must not clear the detected command: %q", cand.Command)
	}

	// Sticky across a sidecar restart.
	fresh, err := NewVerifyStoreAt(path, detectPath)
	if err != nil {
		t.Fatalf("reload NewVerifyStoreAt: %v", err)
	}
	if cand, ok := fresh.ProposalFor(dir); !ok || !cand.Dismissed {
		t.Fatalf("reloaded dismiss = (%+v,%v) want dismissed", cand, ok)
	}

	s.UndismissProposal(dir)
	if cand, ok := s.ProposalFor(dir); !ok || cand.Dismissed || cand.DismissedAt != "" {
		t.Fatalf("after undismiss = (%+v,%v) want not-dismissed", cand, ok)
	}
}

func TestVerifyToDTOSuggestionState(t *testing.T) {
	const dir = "/tmp/project-dto"
	proj := wire.SettingsScopeProject
	cases := []struct {
		name    string
		cfg     VerifyConfig
		detect  VerifyDetectCandidate
		hasDet  bool
		want    wire.VerifySuggestionState
		wantCmd string
	}{
		{"unknown-no-detect", VerifyConfig{}, VerifyDetectCandidate{}, false, wire.VerifySuggestionStateUnknown, ""},
		{"waiting-empty-detect", VerifyConfig{}, VerifyDetectCandidate{}, true, wire.VerifySuggestionStateWaiting, ""},
		{"suggest", VerifyConfig{}, VerifyDetectCandidate{Command: "./task check", Source: "README.md"}, true, wire.VerifySuggestionStateSuggest, "./task check"},
		{"dismissed", VerifyConfig{}, VerifyDetectCandidate{Command: "./task check", Dismissed: true}, true, wire.VerifySuggestionStateDismissed, "./task check"},
		{"accepted-beats-dismissed", VerifyConfig{Test: "go test ./..."}, VerifyDetectCandidate{Command: "./task check", Dismissed: true}, true, wire.VerifySuggestionStateAccepted, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := VerifyToDTO(proj, dir, tc.cfg, tc.detect, tc.hasDet, nil)
			if got.SuggestionState != tc.want {
				t.Fatalf("suggestion_state = %q want %q", got.SuggestionState, tc.want)
			}
			if got.DetectedCommand != tc.wantCmd {
				t.Fatalf("detected_command = %q want %q", got.DetectedCommand, tc.wantCmd)
			}
		})
	}

	// Global scope carries no suggestion semantics.
	if got := VerifyToDTO(wire.SettingsScopeGlobal, "", VerifyConfig{}, VerifyDetectCandidate{}, false, nil); got.SuggestionState != "" {
		t.Fatalf("global suggestion_state = %q want empty", got.SuggestionState)
	}
}
