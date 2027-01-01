package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	plainText  = "the plain word"
	closedText = "the closed word"
)

// A built-in command that walks a folder comes to files that it does not name.
// A path rule holds for each of them: a reading walk leaves the file out and
// says so, and a change to the whole folder is settled before it starts.
func TestPathRulesHoldForFilesThatAWalkComesTo(t *testing.T) {
	p := newProgramHost(t)
	for _, tc := range []struct {
		name, command string
		// walks reads the folder without naming the file, so nobody is asked.
		walks bool
		// gone and made are what the command leaves behind once it is allowed.
		gone, made string
	}{
		{name: "search", command: "grep -r word box", walks: true},
		{name: "indexed search", command: "rg word box", walks: true},
		{name: "named file", command: "cat box/private/key.txt"},
		{name: "copy", command: "cp -r box copy", made: "copy/private/key.txt"},
		{name: "remove", command: "rm -r box", gone: "box"},
		{name: "move", command: "mv box moved", gone: "box", made: "moved/private/key.txt"},
		{name: "copy of the file", command: "cp box/private/key.txt key.txt", made: "key.txt"},
		{name: "move of the file", command: "mv box/private/key.txt key.txt", gone: "box/private/key.txt", made: "key.txt"},
	} {
		for _, pattern := range []string{"box/private", "key.txt", "**/private/*"} {
			start := func(t *testing.T, effect string) ruledCall {
				t.Helper()
				c := p.inChat(t, ruledAttempt{calls: toolcontract.ToolCommand, args: map[string]any{"command": tc.command}},
					fmt.Sprintf("  - category: path\n    pattern: %q\n    effect: %s\n", pattern, effect))
				testutil.FailErr(t, "make the folder", os.MkdirAll(filepath.Join(c.dir, "box", "private"), 0o755))
				testutil.FailErr(t, "write the plain file", os.WriteFile(filepath.Join(c.dir, "box", "open.txt"), []byte(plainText+"\n"), 0o600))
				testutil.FailErr(t, "write the closed file", os.WriteFile(filepath.Join(c.dir, "box", "private", "key.txt"), []byte(closedText+"\n"), 0o600))
				return c
			}
			unchanged := func(t *testing.T, c ruledCall) {
				t.Helper()
				for _, rel := range []string{"box/open.txt", "box/private/key.txt"} {
					if _, err := os.Lstat(filepath.Join(c.dir, rel)); err != nil {
						t.Errorf("%s is gone: %v", rel, err)
					}
				}
				if tc.made != "" {
					if _, err := os.Lstat(filepath.Join(c.dir, strings.Split(tc.made, "/")[0])); err == nil {
						t.Errorf("%s was made", tc.made)
					}
				}
			}
			leftOut := func(t *testing.T, got string) {
				t.Helper()
				if !strings.Contains(got, plainText) || strings.Contains(got, closedText) {
					t.Errorf("the search gave %s", got)
				}
				if !strings.Contains(got, policycode.PathRuleLeftOut.String()) || !strings.Contains(got, pattern) {
					t.Errorf("the result does not say what was left out: %s", got)
				}
			}
			t.Run(tc.name+"/"+pattern+"/denied", func(t *testing.T) {
				c := start(t, "deny")
				asked := 0
				testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool { asked++; c.decline(t, card); return true }))
				got := c.result(t)
				if asked != 0 {
					t.Errorf("%d cards for a rule that denies", asked)
				}
				unchanged(t, c)
				if tc.walks {
					leftOut(t, got)
				} else if !strings.Contains(got, policycode.ApprovalRuleDenied.String()) || strings.Contains(got, closedText) {
					t.Errorf("the refusal is %s", got)
				}
			})
			for _, approve := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/asked/%t", tc.name, pattern, approve), func(t *testing.T) {
					c := start(t, "ask")
					var cards []string
					done := c.cards(t, func(card wire.CheckpointEvent) bool {
						raw, err := json.Marshal(card.ToolApproval)
						testutil.FailErr(t, "encode the card", err)
						cards = append(cards, string(raw))
						unchanged(t, c)
						_, err = c.h.Sessions.Checkpoints.ResolveCheckpoint(c.h.OwnerCtx(t, t.Context()), card.SessionID, card.ID, card.Kind, &hitl.DecisionResult{Approved: approve}, nil)
						testutil.FailErr(t, "answer", err)
						return true
					})
					testutil.FailErr(t, "run", <-done)
					got := c.result(t)
					if tc.walks {
						if len(cards) != 0 {
							t.Errorf("a search asked: %v", cards)
						}
						leftOut(t, got)
						return
					}
					if len(cards) != 1 || !strings.Contains(cards[0], "private") {
						t.Fatalf("%d cards, want one that names the closed place: %v\nresult: %s", len(cards), cards, got)
					}
					if !approve {
						unchanged(t, c)
						if strings.Contains(got, closedText) {
							t.Errorf("a declined command gave %s", got)
						}
						return
					}
					if tc.gone != "" {
						if _, err := os.Lstat(filepath.Join(c.dir, tc.gone)); err == nil {
							t.Errorf("%s is still there: %s", tc.gone, got)
						}
					}
					if tc.made != "" {
						if text, err := os.ReadFile(filepath.Join(c.dir, tc.made)); err != nil || string(text) != closedText+"\n" {
							t.Errorf("%s holds %q, %v: %s", tc.made, text, err, got)
						}
					}
					if tc.gone == "" && tc.made == "" && !strings.Contains(got, closedText) {
						t.Errorf("the approved file was not read: %s", got)
					}
				})
			}
		}
	}
}
