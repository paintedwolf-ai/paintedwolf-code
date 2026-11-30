package naming

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
)

func TestTrimSessionTitleEnforcesMaxRunes(t *testing.T) {
	long := strings.Repeat("a", maxSessionTitleRunes+10)
	got := trimSessionTitle(long)
	if len([]rune(got)) > maxSessionTitleRunes {
		t.Fatalf("title rune count = %d want <= %d", len([]rune(got)), maxSessionTitleRunes)
	}
	if got != strings.Repeat("a", maxSessionTitleRunes) {
		t.Fatalf("title = %q want %d runes of a", got, maxSessionTitleRunes)
	}
}

func TestTrimSessionTitlePreservesWordBoundary(t *testing.T) {
	got := trimSessionTitle("Secrets Tool Testing Across Real-World Contexts")
	if got != "Secrets Tool Testing Across Real-World" {
		t.Fatalf("title = %q want whole-word truncation", got)
	}
}

func TestTrimSessionTitleStripsQuotesAndTrailingPunct(t *testing.T) {
	got := trimSessionTitle(`  "Fix login bug!"  `)
	if got != "Fix login bug" {
		t.Fatalf("title = %q want %q", got, "Fix login bug")
	}
}

type recordingNamer struct {
	err    error
	calls  int
	text   string
	system string
	user   string
}

func (r *recordingNamer) Name(_ context.Context, system, user string) (string, error) {
	r.calls++
	r.system = system
	r.user = user
	return r.text, r.err
}

func TestNameSessionCallsNamerWhenNotMock(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")
	ctx := context.Background()
	rec := &recordingNamer{text: "Todo CLI"}
	got := NameSession(ctx, rec, "Build a CLI todo tracker with SQLite persistence")
	if rec.calls != 1 {
		t.Fatalf("Name calls = %d want 1", rec.calls)
	}
	if got != "Todo CLI" {
		t.Fatalf("title = %q want %q", got, "Todo CLI")
	}
	if rec.system == "" {
		t.Fatal("system prompt was empty")
	}
	if rec.user != "Build a CLI todo tracker with SQLite persistence" {
		t.Fatalf("user prompt = %q", rec.user)
	}
}

func TestNameSessionSkipsNamerUnderMock(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()
	rec := &recordingNamer{text: "ignored"}
	got := NameSession(ctx, rec, "Build a CLI todo tracker with SQLite persistence")
	if rec.calls != 0 {
		t.Fatalf("Name calls = %d want 0 under mock", rec.calls)
	}
	want := trimSessionTitle("Build a CLI todo tracker with SQLite persistence")
	if got != want {
		t.Fatalf("title = %q want truncated %q", got, want)
	}
}

func TestSessionNamerUsesPlaneWhenServiceWired(t *testing.T) {
	policy, err := llm.NewPolicyStore()
	if err != nil {
		t.Fatalf("policy store: %v", err)
	}
	svc := &llm.Service{
		Registry: &llm.Registry{},
		Policy:   policy,
		Utility:  llm.NewUtilityPlane(),
	}
	mgr := New(nil, nil, nil, nil, svc, nil)

	namer := mgr.namer(nil, "session_title", "/tmp/proj")
	if _, ok := namer.(llm.PlaneNamer); !ok {
		t.Fatalf("namer type = %T want llm.PlaneNamer", namer)
	}
}

func TestSessionNamerDoesNotBypassTheRoutedUtilityPlane(t *testing.T) {
	mgr := New(nil, nil, nil, nil, nil, nil)
	if namer := mgr.namer(nil, "session_title", "/tmp/proj"); namer != nil {
		t.Fatalf("namer type = %T want nil without routed utility service", namer)
	}
}

func TestGeneratedTitleShapeUsesOriginalSubject(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")
	const subject = "Tell me about this repo"
	if got := NameSession(t.Context(), &recordingNamer{err: errors.New("model unavailable")}, subject); got != subject {
		t.Fatalf("title after model failure = %q", got)
	}
	for _, tc := range []struct{ answer, want string }{
		{"I cannot access this repository without additional information.", subject},
		{"I cannot access that", subject}, {"Sure, here you go", subject}, {"#\n#", subject}, {"...", subject},
		{"Cannot access repository", "Cannot access repository"},
	} {
		if got := NameSession(t.Context(), &recordingNamer{text: tc.answer}, subject); got != tc.want {
			t.Fatalf("answer %q: title=%q want %q", tc.answer, got, tc.want)
		}
	}
}
