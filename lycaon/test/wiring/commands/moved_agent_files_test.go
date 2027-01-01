package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A folder can carry files that steer agents into or out of the place where
// they are read. Its move asks about each of them on one card before anything
// changes, also in a project without path rules, and an ordinary folder moves
// without a question.
func TestAMovedFolderAsksAboutTheAgentFilesInside(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	admissiontest.Require(t)
	files := map[string]string{
		"prep/skills/build/SKILL.md": "---\nname: build\ndescription: Build it.\n---\n", "prep/note.txt": plainText + "\n",
		"pkg/sub/AGENTS.md": "Be brief.\n", "pkg/code.txt": plainText + "\n",
		"plain/deep/notes.md": plainText + "\n", "into/kept.txt": plainText + "\n",
	}
	for _, tc := range []struct {
		name, command string
		// named are the agent files on the card, and moved is a file as it lies
		// after the command.
		named []string
		moved string
	}{
		{"into place", "mv prep .agents", []string{".agents/skills/build/SKILL.md"}, ".agents/skills/build/SKILL.md"},
		{"out of place", "mv .paintedwolf old", []string{".paintedwolf/approvals.yaml"}, "old/approvals.yaml"},
		{"parent folder", "mv pkg moved", []string{"pkg/sub/AGENTS.md"}, "moved/sub/AGENTS.md"},
		{"after an ordinary folder", "mv plain pkg into", []string{"pkg/sub/AGENTS.md"}, "into/pkg/sub/AGENTS.md"},
		{"git move", "git mv prep .agents", []string{".agents/skills/build/SKILL.md"}, ".agents/skills/build/SKILL.md"},
		{"git move after an ordinary folder", "git mv plain pkg into", []string{"pkg/sub/AGENTS.md"}, "into/pkg/sub/AGENTS.md"},
		{"program", `python3 -c "import os; os.rename('prep', '.agents')"`, []string{".agents/skills/build/SKILL.md"}, ".agents/skills/build/SKILL.md"},
		{"copy", "cp -r prep .agents", []string{".agents/skills/build/SKILL.md"}, ".agents/skills/build/SKILL.md"},
		{"ordinary folder", "mv plain moved", nil, "moved/deep/notes.md"},
		{"ordinary folder by git", "git mv plain moved", nil, "moved/deep/notes.md"},
	} {
		for _, approve := range []bool{false, true} {
			name := tc.name + map[bool]string{false: "/declined", true: "/approved"}[approve]
			if tc.named == nil && !approve {
				continue
			}
			t.Run(name, func(t *testing.T) {
				s := p.program(t, tc.command, "")
				s.add(t, files)
				if strings.HasPrefix(tc.command, "git ") {
					gittest.InitCommit(t, s.dir, "start")
				}
				c := ruledCall{s, func() error { return s.prompt(t.Context()) }}
				before := s.entries(t)
				var cards []string
				done := c.cards(t, func(card wire.CheckpointEvent) bool {
					raw, err := json.Marshal(card.ToolApproval)
					testutil.FailErr(t, "encode the card", err)
					cards = append(cards, string(raw))
					if now := s.entries(t); !slices.Equal(now, before) {
						t.Errorf("before the answer the project has %v, want %v", now, before)
					}
					c.answer(t, card, approve)
					return true
				})
				testutil.FailErr(t, "run", <-done)
				if want := min(len(tc.named), 1); len(cards) != want {
					t.Fatalf("%d cards, want %d: %v\nresult: %s", len(cards), want, cards, c.result(t))
				}
				for _, name := range tc.named {
					if !strings.Contains(cards[0], name) {
						t.Errorf("the card does not name %s: %s", name, cards[0])
					}
				}
				_, err := os.Stat(filepath.Join(s.dir, filepath.FromSlash(tc.moved)))
				if approve && err != nil {
					t.Errorf("after the answer %s: %v\nresult: %s", tc.moved, err, c.result(t))
				}
				if approve {
					return
				}
				if now := s.entries(t); !os.IsNotExist(err) || !slices.Equal(now, before) {
					t.Errorf("after a no the project has %v, want %v", now, before)
				}
			})
		}
	}
}
