package transcript

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func toolResultMessages() []api.Message {
	return []api.Message{
		{
			Role:      api.MessageRoleSystem,
			Content:   "system prompt",
			Origin:    api.MessageOriginHost,
			Authority: api.ContentAuthoritySystem,
			TrustTier: api.ContentTrustTierTrusted,
		},
		{Role: api.MessageRoleUser, Content: "do the thing"},
		{
			Role:      api.MessageRoleTool,
			Content:   "line one\nline two\nline three",
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
		},
	}
}

func TestProjectModelMessagesIsIdempotent(t *testing.T) {
	once := Project(toolResultMessages())
	twice := Project(once)
	thrice := Project(twice)

	if len(once) != len(twice) || len(twice) != len(thrice) {
		t.Fatalf("message count drifted: %d, %d, %d", len(once), len(twice), len(thrice))
	}
	for i := range once {
		if once[i].Content != twice[i].Content {
			t.Fatalf("message %d changed on second projection:\n once: %q\ntwice: %q",
				i, once[i].Content, twice[i].Content)
		}
		if once[i].Content != thrice[i].Content {
			t.Fatalf("message %d changed on third projection:\n  once: %q\nthrice: %q",
				i, once[i].Content, thrice[i].Content)
		}
		if once[i].Role != twice[i].Role {
			t.Fatalf("message %d role changed on reprojection: %q -> %q",
				i, once[i].Role, twice[i].Role)
		}
	}
}

func TestProjectModelMessagesMarksEachDataLineOnce(t *testing.T) {
	out := Project(Project(Project(toolResultMessages())))

	var tool string
	for _, m := range out {
		if m.Role == api.MessageRoleTool {
			tool = m.Content
		}
	}
	if tool == "" {
		t.Fatal("no tool message in projection")
	}
	if n := strings.Count(tool, "Data from tool"); n != 1 {
		t.Fatalf("data header count = %d, want 1: %q", n, tool)
	}
	if strings.Contains(tool, "⟦D") {
		t.Fatalf("legacy data marker in projection: %q", tool)
	}
}

func TestProjectModelMessagesLeavesInstructionsUnmarked(t *testing.T) {
	out := Project(Project(toolResultMessages()))
	for _, m := range out {
		if m.Role != api.MessageRoleUser {
			continue
		}
		if strings.Contains(m.Content, "Data from") {
			t.Fatalf("user instruction was data-marked: %q", m.Content)
		}
	}
}

func TestProjectModelMessagesAddsNoticeOnce(t *testing.T) {
	out := Project(Project(Project(toolResultMessages())))
	joined := ""
	for _, m := range out {
		joined += m.Content + "\n"
	}
	if n := strings.Count(joined, ContentAuthorityNotice(AudienceUtility)); n != 1 {
		t.Fatalf("authority notice appears %d times, want 1", n)
	}
}

// The notice is recognised by its typed part, so reprojecting for any audience
// keeps the one already present, and a transcript without one gains exactly one.
func TestProjectForEveryAudienceCarriesOneTypedNotice(t *testing.T) {
	inputs := map[string][]api.Message{
		"standalone": {{Role: api.MessageRoleUser, Content: "hello"}},
		"merged":     toolResultMessages(),
	}
	countNotices := func(messages []api.Message) int {
		n := 0
		for _, msg := range messages {
			for _, part := range msg.ContentParts {
				if part.Source == api.ContentSourceAuthorityNotice {
					n++
				}
			}
		}
		return n
	}
	for name, input := range inputs {
		for first := range audienceToolTextNotices {
			once := ProjectFor(first, input)
			if n := countNotices(once); n != 1 {
				t.Fatalf("%s for %s: %d notices, want 1", name, first, n)
			}
			for second := range audienceToolTextNotices {
				twice := ProjectFor(second, once)
				if n := countNotices(twice); n != 1 || len(twice) != len(once) {
					t.Fatalf("%s for %s then %s: %d notices in %d messages, want 1 in %d", name, first, second, n, len(twice), len(once))
				}
				for i := range once {
					if twice[i].Content != once[i].Content {
						t.Fatalf("%s for %s then %s: message %d changed", name, first, second, i)
					}
				}
			}
		}
	}
}

// An audience the table does not declare is refused rather than given a
// default notice.
func TestContentAuthorityNoticeRefusesUndeclaredAudience(t *testing.T) {
	undeclared := ContentAudience("undeclared")
	if _, declared := audienceToolTextNotices[undeclared]; declared {
		t.Fatalf("%q is declared", undeclared)
	}
	defer func() {
		if recover() == nil {
			t.Fatalf("%q produced a notice", undeclared)
		}
	}()
	ContentAuthorityNotice(undeclared)
}
