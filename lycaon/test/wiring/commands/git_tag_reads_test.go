package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Only following a tag to the file should ask, even through a second tag.
func TestTagApprovalFollowsTheDisplayedObject(t *testing.T) {
	root := copyRefusalProject(t, newRefusalTemplate(t)).project
	config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
	s := newProgramHost(t).withClientAt(t, root, llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
	s.h.SeedProgress(t, t.Context(), s.session)
	testutil.FailErr(t, "write payload", os.WriteFile(filepath.Join(root, "held.txt"), []byte("file payload\n"), 0o600))
	gittest.CommitAll(t, root, "held file")
	gittest.Run(t, root, "tag", "-a", "inner", "-m", "inner note", "HEAD:held.txt")
	gittest.Run(t, root, "tag", "-a", "outer", "-m", "outer note", "inner")
	testutil.FailErr(t, "set path rule", os.WriteFile(filepath.Join(root, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals),
		[]byte("rules:\n  - {category: path, pattern: 'held.txt', effect: ask}\n"), 0o600))
	for _, test := range []struct {
		id, command string
		wantCards   int
	}{
		{"annotation", "git cat-file -p outer", 0},
		{"direct", "git show inner", 1},
		{"nested", "git show outer", 1},
	} {
		config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: test.id, Name: "command", Args: map[string]any{"command": test.command}}}
		cards := 0
		promptDeciding(t, s, func(t *testing.T, s *commandProgramSession, card wire.CheckpointEvent) {
			cards++
			declineCard(t, s, card)
		})
		out := s.outcome(t, test.id)
		if cards != test.wantCards || strings.Contains(out.Stdout, "file payload") || test.wantCards == 0 && !strings.Contains(out.Stdout, "outer note") {
			t.Errorf("%s raised %d cards and printed %q", test.command, cards, out.Stdout)
		}
	}
}

// A leading newline belongs to the first name, even after a tag annotation.
func TestGitListingsKeepTheFirstFilenameWhole(t *testing.T) {
	root := copyRefusalProject(t, newRefusalTemplate(t)).project
	write := func(value string) {
		for _, name := range []string{"\nheld.txt", "beside.txt"} {
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, name), []byte(value+"\n"), 0o600))
		}
	}
	write("first")
	gittest.CommitAll(t, root, "first")
	write("second")
	gittest.CommitAll(t, root, "second")
	gittest.Run(t, root, "tag", "-a", "release-note", "-m", "note", "HEAD")
	write("third")
	config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
	s := newProgramHost(t).withClientAt(t, root, llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
	s.h.SeedProgress(t, t.Context(), s.session)
	for _, phase := range []string{"before", "after"} {
		if phase == "after" {
			testutil.FailErr(t, "set path rule", os.WriteFile(filepath.Join(root, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals),
				[]byte("rules:\n  - {category: path, pattern: '*held.txt', effect: ask}\n"), 0o600))
		}
		for _, command := range []string{"ls-files", "diff", "log -p", "show HEAD", "show release-note"} {
			id := phase + "-" + strings.ReplaceAll(command, " ", "-")
			config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: id, Name: "command", Args: map[string]any{"command": "git " + command}}}
			before := approvalCards(t, s)
			promptDeciding(t, s, declineCard)
			out := s.outcome(t, id)
			if approvalCards(t, s) != before || !strings.Contains(out.Stdout, "beside.txt") || strings.Contains(out.Stdout, "held.txt") != (phase == "before") {
				t.Errorf("%s rule, git %s: %q", phase, command, out.Stdout)
			}
		}
	}
}
