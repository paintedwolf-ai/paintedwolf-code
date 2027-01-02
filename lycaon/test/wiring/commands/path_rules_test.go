package commands

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	plainText  = "the plain word"
	closedText = "the closed word"
	newText    = "the new word"
)

// boxFiles are a folder with one file that the rules of a test close.
var boxFiles = map[string]string{"box/open.txt": plainText + "\n", "box/private/key.txt": closedText + "\n"}

func (s *commandProgramSession) add(t *testing.T, files map[string]string) {
	t.Helper()
	for rel, text := range files {
		path := filepath.Join(s.dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "make the folder of "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(path, []byte(text), 0o600))
	}
}

func (s *commandProgramSession) link(t *testing.T, links map[string]string) {
	t.Helper()
	for rel, target := range links {
		testutil.FailErr(t, "link "+rel, os.Symlink(target, filepath.Join(s.dir, rel)))
	}
}

func pathRule(pattern, effect string) string {
	return fmt.Sprintf("  - category: path\n    pattern: %q\n    effect: %s\n", pattern, effect)
}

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
				s := p.program(t, tc.command, pathRule(pattern, effect))
				s.add(t, boxFiles)
				return ruledCall{s, func() error { return s.prompt(t.Context()) }}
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
				} else if !strings.Contains(got, policycode.ApprovalRuleDenied.String()) || !strings.Contains(got, filepath.Join(c.dir, "box", "private")) || !strings.Contains(got, pattern) || strings.Contains(got, closedText) {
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
						c.answer(t, card, approve)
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
					// The name rule covers the file a command reads and the one it makes.
					if made := filepath.Join(c.dir, "key.txt"); pattern == "key.txt" && tc.made == "key.txt" && !strings.Contains(cards[0], made) {
						t.Errorf("the card does not name %s: %s", made, cards[0])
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

// A worker works in its own copy of the project. A rule for a project file
// holds for that copy as it does in the chat.
func TestPathRulesHoldForFilesThatAWorkersWalkComesTo(t *testing.T) {
	p := newProgramHost(t)
	for _, tc := range []struct {
		name, command string
		walks         bool
	}{
		{name: "search", command: "grep -r word box", walks: true},
		{name: "named file", command: "cat box/private/key.txt"},
		{name: "copy", command: "cp -r box copy && cat copy/private/key.txt"},
		{name: "remove", command: "rm -r box && ls"},
	} {
		for _, effect := range []string{"deny", "ask"} {
			for _, approve := range []bool{false, true} {
				if approve && (effect == "deny" || tc.walks) {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/%t", tc.name, effect, approve), func(t *testing.T) {
					c := p.inWorker(t, ruledAttempt{calls: toolcontract.ToolCommand, args: map[string]any{"command": tc.command}, files: boxFiles}, pathRule("box/private", effect))
					cards := 0
					done := c.cards(t, func(card wire.CheckpointEvent) bool {
						cards++
						c.answer(t, card, approve)
						return true
					})
					testutil.FailErr(t, "run", <-done)
					got := c.result(t)
					wanted := 0
					if effect == "ask" && !tc.walks {
						wanted = 1
					}
					if cards != wanted {
						t.Errorf("%d cards, want %d: %s", cards, wanted, got)
					}
					switch {
					case tc.walks:
						if !strings.Contains(got, plainText) || !strings.Contains(got, policycode.PathRuleLeftOut.String()) || strings.Contains(got, closedText) {
							t.Errorf("the search gave %s", got)
						}
					case !approve:
						if strings.Contains(got, closedText) || effect == "deny" && !strings.Contains(got, policycode.ApprovalRuleDenied.String()) {
							t.Errorf("the refusal is %s", got)
						}
					case tc.name == "remove":
						if strings.Contains(got, policycode.ApprovalRuleDenied.String()) || !strings.Contains(got, `"status":0`) {
							t.Errorf("the approved removal gave %s", got)
						}
					default:
						if !strings.Contains(got, closedText) {
							t.Errorf("the approved command gave %s", got)
						}
					}
					for rel, text := range boxFiles {
						if kept, err := os.ReadFile(filepath.Join(c.dir, filepath.FromSlash(rel))); err != nil || string(kept) != text {
							t.Errorf("the project's %s holds %q, %v", rel, kept, err)
						}
					}
				})
			}
		}
	}
}

// A rule is about a file, not about the way a command writes its path or the
// program that opens it. Without the rule each of these commands works.
func TestAPathRuleHoldsForEverySpellingAndProgram(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	// The sandbox holds a rule for an installed program.
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	service := p.h.Server.Admin.Settings.Service
	save := func(t *testing.T, rules ...settings.ApprovalRule) {
		t.Helper()
		testutil.FailErr(t, "save the rules", service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureBalanced, Rules: rules}))
	}
	links := map[string]string{"linked": "box"}
	for _, access := range []struct{ name, command string }{
		{"built-in read", "cat %s"},
		{"built-in write", "sed -i 's/closed/changed/' %s"},
		{"redirect", "printf 'changed' > %s"},
		{"installed read", "/bin/cat %s"},
		{"installed write", "/bin/sh -c 'printf changed > \"$0\"' %s"},
	} {
		for _, spelling := range []struct{ name, path string }{
			{"relative", "box/private/key.txt"},
			{"absolute", `"$PWD/box/private/key.txt"`},
			{"through a link", "linked/private/key.txt"},
		} {
			for _, place := range []string{"chat", "worker"} {
				if place == "worker" && spelling.name == "through a link" && (access.name == "built-in write" || access.name == "redirect") {
					continue // A worker's own commands never write through a link.
				}
				for _, form := range []string{"no rule", "folder", "full path"} {
					t.Run(strings.Join([]string{access.name, spelling.name, place, form}, "/"), func(t *testing.T) {
						save(t)
						command := fmt.Sprintf(access.command, spelling.path) + " && printf 'it %s' worked"
						var c ruledCall
						if place == "worker" {
							c = p.inWorker(t, ruledAttempt{calls: toolcontract.ToolCommand, args: map[string]any{"command": command}, files: boxFiles, links: links}, "")
						} else {
							s := p.program(t, command, "")
							s.add(t, boxFiles)
							s.link(t, links)
							c = ruledCall{s, func() error { return s.prompt(t.Context()) }}
						}
						rule := settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: "box/private", Effect: settings.ApprovalEffectDeny}
						if form == "full path" {
							rule.Pattern = filepath.Join(c.dir, "box", "private", "key.txt")
						}
						if form != "no rule" {
							save(t, rule)
						}
						testutil.FailErr(t, "run", c.run())
						got := c.result(t)
						if form == "no rule" {
							if !strings.Contains(got, "it worked") {
								t.Fatalf("without a rule the command gave %s", got)
							}
							return
						}
						if strings.Contains(got, "it worked") || strings.Contains(got, closedText) {
							t.Errorf("the rule did not hold: %s", got)
						}
						if !strings.Contains(got, policycode.ApprovalRuleDenied.String()) && !strings.Contains(got, policycode.SandboxPathRuleRefused.String()) {
							t.Errorf("the refusal does not name the rule: %s", got)
						}
						if kept, err := os.ReadFile(filepath.Join(c.dir, "box/private/key.txt")); err != nil || string(kept) != closedText+"\n" {
							t.Errorf("the project's file holds %q, %v", kept, err)
						}
					})
				}
			}
		}
	}
}

// A name counts from the project folder, for built-in commands and for programs.
// The folder can have the name itself, which closes none of its files, while a
// folder of that name in it is closed.
func TestANameRuleCountsFromTheProjectFolder(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	for _, program := range []string{"cat", "/bin/cat"} {
		for _, inside := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", program, inside), func(t *testing.T) {
				file, want := "open.txt", plainText
				if inside {
					file, want = "vault/key.txt", closedText
				}
				dir := filepath.Join(t.TempDir(), "vault")
				testutil.FailErr(t, "make the project", os.Mkdir(dir, 0o755))
				s := p.withClientAt(t, dir, programModel(map[string]any{"command": program + " " + file}), wire.CreateSessionRequest{}, pathRule("vault", "deny"))
				s.h.SeedProgress(t, t.Context(), s.session)
				s.add(t, map[string]string{"open.txt": plainText + "\n", "vault/key.txt": closedText + "\n"})
				testutil.FailErr(t, "run", s.prompt(t.Context()))
				if got := s.result(t); strings.Contains(got, want) == inside {
					t.Errorf("reading %s gave %s", file, got)
				}
			})
		}
	}
}

// A command that takes several files, or a folder with a link in it, is settled
// as a whole before it changes anything.
func TestPathRulesSettleAWholeCommandBeforeItsFirstChange(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	admissiontest.Require(t)
	files := map[string]string{
		"one/open.txt": plainText + "\n", "two/open.txt": plainText + "\n", "two/key.txt": closedText + "\n",
		"first.txt": plainText + "\n", "second.txt": closedText + "\n", "into/kept.txt": plainText + "\n",
		"change.patch": replacement("first.txt", plainText) + replacement("second.txt", closedText),
		"two.tar":      tarOf(t, "first.txt", "second.txt"),
		"two.zip":      zipOf(t, "first.txt", "second.txt"),
	}
	links := map[string]string{"one/linked.txt": "../second.txt", "alias.txt": "first.txt"}
	for _, tc := range []struct {
		name, command, pattern string
		// named are on the one card, and result is the file the command makes
		// once it is allowed, with the text it then has.
		named        []string
		result, text string
	}{
		{"link in a copied folder", "cp -r one copied", "./second.txt", []string{"linked.txt"}, "copied/linked.txt", closedText},
		{"remove", "rm -r one two", "two", []string{"two"}, "", ""},
		{"remove what is below", "rm -r one two", "two/key.txt", []string{"two/key.txt"}, "", ""},
		{"remove both", "rm -r one two", "open.txt", []string{"one/open.txt", "two/open.txt"}, "", ""},
		{"remove files", "rm first.txt second.txt", "second.txt", []string{"second.txt"}, "", ""},
		{"move", "mv one two into", "two/key.txt", []string{"two/key.txt"}, "into/two/key.txt", closedText},
		{"move files", "mv first.txt second.txt into", "second.txt", []string{"second.txt"}, "into/second.txt", closedText},
		{"move to a closed place", "mv first.txt second.txt into", "into/second.txt", []string{"into/second.txt"}, "into/second.txt", closedText},
		{"move a link", "mv alias.txt moved.txt", "alias.txt", []string{"alias.txt"}, "moved.txt", plainText},
		{"remove a link", "rm alias.txt", "alias.txt", []string{"alias.txt"}, "", ""},
		{"copy", "cp -r one two into", "two/key.txt", []string{"two/key.txt"}, "into/two/key.txt", closedText},
		{"copy to a closed place", "cp first.txt second.txt into", "into/second.txt", []string{"into/second.txt"}, "into/second.txt", closedText},
		{"copy two closed files", "cp one/open.txt two/key.txt into", "[ot][nw][eo]/*", []string{"one/open.txt", "two/key.txt"}, "into/key.txt", closedText},
		{"edit in place", "sed -i 's/plain\\|closed/new/' first.txt second.txt", "second.txt", []string{"second.txt"}, "second.txt", newText},
		{"write to several", "printf 'the new word\\n' | tee first.txt second.txt", "second.txt", []string{"second.txt"}, "second.txt", newText},
		{"mode", "chmod 755 first.txt second.txt", "second.txt", []string{"second.txt"}, "second.txt", closedText},
		{"compress", "gzip first.txt second.txt", "second.txt", []string{"second.txt"}, "", ""},
		{"compress to a closed place", "gzip first.txt second.txt", "second.txt.gz", []string{"second.txt.gz"}, "", ""},
		{"create", "touch new.txt other.txt", "other.txt", []string{"other.txt"}, "", ""},
		{"create folders", "mkdir new other", "other", []string{"other"}, "", ""},
		{"remove folders", "rmdir empty/one empty/two", "empty/two", []string{"empty/two"}, "", ""},
		{"remove what is found", "find one/open.txt two -name '*.txt' -delete", "two/key.txt", []string{"two/key.txt"}, "", ""},
		{"unpack", "tar -xf two.tar -C into", "into/second.txt", []string{"into/second.txt"}, "into/second.txt", newText},
		{"unpack into a new folder", "unzip -q two.zip -d fresh", "fresh/second.txt", []string{"fresh/second.txt"}, "fresh/second.txt", newText},
		{"patch", "patch -p1 < change.patch", "second.txt", []string{"second.txt"}, "second.txt", newText},
		{"git apply", "git apply change.patch", "second.txt", []string{"second.txt"}, "second.txt", newText},
		{"git move", "git mv first.txt second.txt into", "second.txt", []string{"second.txt"}, "into/second.txt", closedText},
		{"git move to a closed place", "git mv first.txt second.txt into", "into/second.txt", []string{"into/second.txt"}, "into/second.txt", closedText},
		{"git move folders", "git mv one two into", "two/key.txt", []string{"two/key.txt"}, "into/two/key.txt", closedText},
		{"git remove", "git rm first.txt second.txt", "second.txt", []string{"second.txt"}, "", ""},
		{"git remove what is below", "git rm -r into two", "two/key.txt", []string{"two/key.txt"}, "", ""},
		{"git remove a folder", "git rm -r two", "two", []string{"two"}, "", ""},
		{"git restore a link", "git restore turned.txt", "turned.txt", []string{"turned.txt"}, "turned.txt", plainText},
		{"patch trial", "patch --dry-run -p1 < change.patch", "second.txt", []string{"second.txt"}, "", "checking file second.txt"},
		{"git apply trial", "git apply --check change.patch && echo fits", "second.txt", []string{"second.txt"}, "", "fits"},
		{"git remove trial", "git rm -n first.txt second.txt", "second.txt", []string{"second.txt"}, "", "rm 'second.txt'"},
		{"git untrack", "git rm --cached second.txt", "second.txt", []string{"second.txt"}, "", "rm 'second.txt'"},
		{"link by its name", "cat alias.txt", "alias.txt", []string{"alias.txt"}, "", plainText},
		{"link by its path", "cat ./alias.txt", "./alias.txt", []string{"alias.txt"}, "", plainText},
		{"link by its full path", `cat "$PWD/alias.txt"`, "./alias.txt", []string{"alias.txt"}, "", plainText},
	} {
		for _, answer := range []string{"denied", "declined", "approved"} {
			t.Run(tc.name+"/"+answer, func(t *testing.T) {
				effect := "ask"
				if answer == "denied" {
					effect = "deny"
				}
				s := p.program(t, tc.command, pathRule(tc.pattern, effect))
				s.add(t, files)
				s.link(t, links)
				testutil.FailErr(t, "make the empty folders", errors.Join(os.MkdirAll(filepath.Join(s.dir, "empty/one"), 0o755), os.Mkdir(filepath.Join(s.dir, "empty/two"), 0o755)))
				if strings.HasPrefix(tc.command, "git ") {
					s.link(t, map[string]string{"turned.txt": "first.txt"})
					gittest.InitCommit(t, s.dir, "start")
					testutil.FailErr(t, "remove the link", os.Remove(filepath.Join(s.dir, "turned.txt")))
					s.link(t, map[string]string{"turned.txt": "second.txt"})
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
					c.answer(t, card, answer == "approved")
					return true
				})
				testutil.FailErr(t, "run", <-done)
				got := c.result(t)
				wanted := 1
				if answer == "denied" {
					wanted = 0
				}
				if len(cards) != wanted {
					t.Fatalf("%d cards, want %d: %v\nresult: %s", len(cards), wanted, cards, got)
				}
				for _, name := range tc.named {
					if wanted == 1 && !strings.Contains(cards[0], name) {
						t.Errorf("the card does not name %s: %s", name, cards[0])
					}
				}
				now := s.entries(t)
				if answer != "approved" {
					if !slices.Equal(now, before) {
						t.Errorf("the project has %v, want %v", now, before)
					}
					if answer == "denied" && !strings.Contains(got, policycode.ApprovalRuleDenied.String()) {
						t.Errorf("the refusal is %s", got)
					}
					return
				}
				switch {
				case tc.result != "":
					if text, err := os.ReadFile(filepath.Join(c.dir, tc.result)); err != nil || string(text) != tc.text+"\n" {
						t.Errorf("%s holds %q, %v: %s", tc.result, text, err, got)
					}
				case tc.text != "":
					if !strings.Contains(got, tc.text) {
						t.Errorf("the approved read gave %s", got)
					}
				case slices.Equal(now, before):
					t.Errorf("the approved command changed nothing: %s", got)
				}
			})
		}
	}
}

// The names in an archive are in no card for the folder it is unpacked into, so
// that answer does not hold for a rule about the files.
func TestAFoldersAnswerDoesNotHoldForNamesInAnArchive(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	admissiontest.Require(t)
	files := map[string]string{
		"into/kept.txt": plainText + "\n",
		"new.patch":     "--- /dev/null\n+++ b/first.txt\n@@ -0,0 +1 @@\n+" + newText + "\n--- /dev/null\n+++ b/sub/second.txt\n@@ -0,0 +1 @@\n+" + newText + "\n",
		"two.tar":       tarOf(t, "first.txt", "sub/second.txt"), "two.zip": zipOf(t, "first.txt", "sub/second.txt"),
	}
	for _, tc := range []struct{ name, command, rule, folder string }{
		{"tar", "tar -xf two.tar -C into", "into/**", "into"},
		{"zip", "unzip -q two.zip -d into", "into/**", "into"},
		{"new folder", "unzip -q two.zip -d fresh", "fresh/**", "fresh"},
		{"every file", "tar -xf two.tar -C into", "**", "into"},
		{"patch", "patch -p1 -d into < new.patch", "into/**", "into"},
		{"git apply", "git apply --directory=into new.patch", "into/**", "into"},
	} {
		for _, approve := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%t", tc.name, approve), func(t *testing.T) {
				s := p.program(t, tc.command, pathRule(tc.rule, "ask"))
				s.add(t, files)
				c, before, shown := ruledCall{s, func() error { return s.prompt(t.Context()) }}, s.entries(t), []string{}
				testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool {
					if now := s.entries(t); !slices.Equal(now, before) {
						t.Errorf("before answer %d the project has %v, want %v", len(shown)+1, now, before)
					}
					raw, err := json.Marshal(card.ToolApproval)
					testutil.FailErr(t, "encode the card", err)
					shown = append(shown, string(raw))
					// The folder gets a yes, and the card with the files the answer under test.
					c.answer(t, card, approve || !strings.Contains(string(raw), "second.txt"))
					return true
				}))
				for _, name := range []string{"first.txt", "sub/second.txt"} {
					path := tc.folder + "/" + name
					if n := len(slices.DeleteFunc(slices.Clone(shown), func(card string) bool { return !strings.Contains(card, path) })); n != 1 {
						t.Errorf("%d of %d cards name %s: %v", n, len(shown), path, shown)
					}
					if _, err := os.Stat(filepath.Join(s.dir, path)); (err == nil) != approve {
						t.Errorf("%s: %v: %s", path, err, c.result(t))
					}
				}
				if len(shown) > 2 || !approve && !slices.Equal(s.entries(t), before) {
					t.Errorf("%d cards, and the project has %v", len(shown), s.entries(t))
				}
			})
		}
	}
}

// Without the sandbox a detection can ask about the command as well. Whatever is
// asked, the files stay as they are until the last answer, and after a refusal.
func TestPathRulesKeepFilesUntilTheLastAnswerWithoutTheSandbox(t *testing.T) {
	t.Setenv("LYCAON_SANDBOX", "off")
	p := newProgramHost(t)
	for name, command := range map[string]string{
		"find":     "find one second.txt -name '*.txt' -delete",
		"remove":   "rm -rf one second.txt",
		"compress": "gzip one/a.txt one/b.txt second.txt",
		"git move": "git mv one second.txt into",
	} {
		for _, tc := range []struct {
			name, effect string
			// declines is the card that gets a no, counted from one.
			declines int
		}{{"denied", "deny", 0}, {"declined", "ask", 1}, {"declined later", "ask", 2}, {"approved", "ask", 0}} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				s := p.program(t, command, pathRule("second.txt", tc.effect))
				s.add(t, map[string]string{"one/a.txt": plainText, "one/b.txt": plainText, "second.txt": closedText, "into/kept.txt": plainText})
				if strings.HasPrefix(command, "git ") {
					gittest.InitCommit(t, s.dir, "start")
				}
				c, before, cards := ruledCall{s, func() error { return s.prompt(t.Context()) }}, s.entries(t), 0
				testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool {
					if now := s.entries(t); !slices.Equal(now, before) {
						t.Errorf("before answer %d the project has %v, want %v", cards+1, now, before)
					}
					cards++
					c.answer(t, card, cards != tc.declines)
					return true
				}))
				refused := tc.effect == "deny" || tc.declines > 0 && cards >= tc.declines
				if now := s.entries(t); slices.Equal(now, before) != refused {
					t.Errorf("after %d cards the project has %v, had %v: %s", cards, now, before, c.result(t))
				}
			})
		}
	}
}

// A detection that concerns the command and none of its files is answered with
// the command, whatever files the command then comes to.
func TestADetectedCommandIsAskedOnce(t *testing.T) {
	p := newProgramHost(t)
	for _, approve := range []bool{true, false} {
		t.Run(fmt.Sprint(approve), func(t *testing.T) {
			s := p.program(t, "find one two -name '*.txt' -delete", "")
			s.add(t, map[string]string{"one/a.txt": plainText, "two/b.txt": plainText, "two/c.txt": plainText})
			c, before, cards := ruledCall{s, func() error { return s.prompt(t.Context()) }}, s.entries(t), 0
			testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool {
				if cards++; !slices.Equal(s.entries(t), before) {
					t.Errorf("before the answer the project has %v", s.entries(t))
				}
				c.answer(t, card, approve)
				return true
			}))
			if now := s.entries(t); cards != 1 || slices.Equal(now, before) == approve {
				t.Errorf("%d cards, and the project has %v: %s", cards, now, c.result(t))
			}
		})
	}
}

// The sandbox proves that a built-in deletion stays in the project, so it asks
// nothing.
func TestADeletionInTheProjectIsQuietInTheSandbox(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	admissiontest.Require(t)
	for name, command := range map[string]string{"find": "find one -name '*.txt' -delete", "remove": "rm -rf one"} {
		t.Run(name, func(t *testing.T) {
			s := p.program(t, command, "")
			s.add(t, map[string]string{"one/a.txt": plainText, "one/b.txt": plainText})
			c, before, cards := ruledCall{s, func() error { return s.prompt(t.Context()) }}, s.entries(t), 0
			testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool { cards++; c.decline(t, card); return true }))
			if now := s.entries(t); cards != 0 || slices.Equal(now, before) {
				t.Errorf("%d cards, and the project has %v: %s", cards, now, c.result(t))
			}
		})
	}
}

// A detection is asked at each deletion it names, before that folder changes, and
// an answer holds for that deletion alone.
func TestADetectionIsAnsweredForTheCommandsItsCardShows(t *testing.T) {
	p := newProgramHost(t)
	for name, command := range map[string]string{
		"written out":        "find earlier -name '*.txt' -delete; find later -name '*.txt' -delete",
		"found by the shell": `find "$(cat 1.name)" -name '*.txt' -delete; find "$(cat 2.name)" -name '*.txt' -delete`,
		"another program":    `find "$(cat 1.name)" -name '*.txt' -delete; rm -rf "$(cat 2.name)"`,
	} {
		for _, declined := range []string{"", "earlier", "later"} {
			t.Run(name+"/declined "+declined, func(t *testing.T) {
				s := p.program(t, command, "")
				s.add(t, map[string]string{"1.name": "earlier", "2.name": "later", "earlier/a.txt": plainText, "earlier/b.txt": plainText, "later/a.txt": plainText, "later/b.txt": plainText})
				left := func(folder string) int {
					found, err := filepath.Glob(filepath.Join(s.dir, folder, "*.txt"))
					testutil.FailErr(t, "list the folder", err)
					return len(found)
				}
				c := ruledCall{s, func() error { return s.prompt(t.Context()) }}
				var asked []string
				testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool {
					raw, err := json.Marshal(card.ToolApproval)
					testutil.FailErr(t, "encode the card", err)
					var named []string
					for _, folder := range []string{"earlier", "later"} {
						if strings.Contains(string(raw), folder) {
							named = append(named, folder)
							if left(folder) != 2 {
								t.Errorf("%s changed before its card", folder)
							}
						}
					}
					if len(named) != 1 {
						t.Errorf("the card names %v: %s", named, raw)
					}
					asked = append(asked, named...)
					c.answer(t, card, !slices.Contains(named, declined))
					return true
				}))
				want := []string{"earlier", "later"}
				if declined == "earlier" {
					want = want[:1]
				}
				if !slices.Equal(asked, want) {
					t.Errorf("asked about %v, want %v: %s", asked, want, c.result(t))
				}
				for _, folder := range []string{"earlier", "later"} {
					removed := slices.Contains(want, folder) && folder != declined
					if got := left(folder); got != 0 && removed || got != 2 && !removed {
						t.Errorf("%s has %d files: %s", folder, got, c.result(t))
					}
				}
			})
		}
	}
}

// replacement is a patch that gives the only line of a file the new text.
func replacement(name, text string) string {
	return fmt.Sprintf("--- a/%[1]s\n+++ b/%[1]s\n@@ -1 +1 @@\n-%[2]s\n+%[3]s\n", name, text, newText)
}

// zipOf is a zip archive of files with the new text.
func zipOf(t *testing.T, names ...string) string {
	t.Helper()
	var out bytes.Buffer
	archive := zip.NewWriter(&out)
	for _, name := range names {
		w, err := archive.Create(name)
		testutil.FailErr(t, "add to the archive", err)
		_, err = io.WriteString(w, newText+"\n")
		testutil.FailErr(t, "fill the archive", err)
	}
	testutil.FailErr(t, "close the archive", archive.Close())
	return out.String()
}

// tarOf is an archive of files with the new text.
func tarOf(t *testing.T, names ...string) string {
	t.Helper()
	var out bytes.Buffer
	archive := tar.NewWriter(&out)
	for _, name := range names {
		testutil.FailErr(t, "start "+name, archive.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(newText) + 1)}))
		_, err := io.WriteString(archive, newText+"\n")
		testutil.FailErr(t, "write "+name, err)
	}
	testutil.FailErr(t, "close the archive", archive.Close())
	return out.String()
}

// entries are the names in the project, each with its mode and text, without the
// bytes of the archives.
func (s *commandProgramSession) entries(t *testing.T) []string {
	t.Helper()
	var out []string
	testutil.FailErr(t, "list the project", filepath.WalkDir(s.dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".paintedwolf" || entry.Name() == ".git" {
			return filepath.SkipDir
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var text []byte
		if info.Mode().IsRegular() && !strings.HasPrefix(entry.Name(), "two.") {
			if text, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		rel, _ := filepath.Rel(s.dir, path)
		out = append(out, fmt.Sprintf("%s %s %q", rel, info.Mode(), text))
		return nil
	}))
	return out
}
