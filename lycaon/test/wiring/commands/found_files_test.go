//go:build darwin || linux

package commands

import (
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// seedSensitive fills dir with ordinary files, a credential file, a key and a
// folder that is a key place where dir is the home folder. Every file holds one
// line.
func seedSensitive(t *testing.T, dir string) {
	t.Helper()
	for _, path := range []string{"a.txt", "sub/b.txt", ".env", "sub/.env", "sub/server.pem", ".ssh/known"} {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755))
		testutil.FailErr(t, "seed "+path, os.WriteFile(filepath.Join(dir, path), []byte("alpha\n"), 0o644))
	}
	testutil.FailErr(t, "link to the credential file", os.Symlink(".env", filepath.Join(dir, "settings")))
}

// feedbackCodes lists what the host told the agent with a call's result.
func (s *commandProgramSession) feedbackCodes(t *testing.T, callID string) []string {
	t.Helper()
	messages, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
	testutil.FailErr(t, "get messages", err)
	var codes []string
	for _, message := range messages {
		if message.Role == wire.MessageRoleTool && message.ToolResult != nil && message.ToolResult.ToolCallID == callID {
			for _, feedback := range message.ToolResult.Feedback {
				codes = append(codes, feedback.Code)
			}
		}
	}
	return codes
}

// foundFilesWalk is what the output of a walk shows and does not show, and
// whether the walk left something out.
type foundFilesWalk struct {
	shows, hides []string
	leavesOut    bool
}

func (w foundFilesWalk) require(t *testing.T, s *commandProgramSession) {
	t.Helper()
	outcome := s.outcome(t, "program-1")
	if outcome.State != "completed" || outcome.StopCode != "" || outcome.Refusal != nil {
		t.Errorf("the walk ended early: %+v %+v", outcome, outcome.Refusal)
	}
	for _, text := range w.shows {
		if !strings.Contains(outcome.Stdout, text) {
			t.Errorf("the output lacks %s:\n%s%s", text, outcome.Stdout, outcome.Stderr)
		}
	}
	for _, text := range w.hides {
		if strings.Contains(outcome.Stdout+outcome.Stderr, text) {
			t.Errorf("the output shows %s:\n%s%s", text, outcome.Stdout, outcome.Stderr)
		}
	}
	if codes := s.feedbackCodes(t, "program-1"); slices.Contains(codes, policycode.FilesLeftOut.String()) != w.leavesOut {
		t.Errorf("want the result to say that files were left out: %v, got %v", w.leavesOut, codes)
	}
}

// Allowed to read a folder outside the project, a walk that reads content leaves
// out what would ask when named, and one that shows names shows every file and
// stays out of a protected folder. Both finish and say so. OUT is the home folder.
func TestAWalkOfAnAllowedFolderLeavesOutSensitiveFiles(t *testing.T) {
	outside := outsideCommandFolder(t)
	t.Setenv("HOME", outside)
	seedSensitive(t, outside)
	content := foundFilesWalk{shows: []string{"b.txt"}, hides: []string{".env", "server.pem", ".ssh", "settings"}, leavesOut: true}
	names := foundFilesWalk{shows: []string{"b.txt", ".env", "server.pem", ".ssh", "settings"}, hides: []string{"known"}, leavesOut: true}
	p := newProgramHost(t, gate.PostureBalanced)
	for command, want := range map[string]foundFilesWalk{
		"grep -Rn alpha OUT":                        content,
		"rg -n --hidden -uu -L alpha OUT":           content,
		"find OUT -type f -exec grep -H alpha {} +": content,
		"grep -rn alpha OUT":                        {shows: []string{"b.txt"}, hides: []string{".env", "server.pem", ".ssh"}, leavesOut: true},
		"find OUT":                                  names,
		"find -L OUT":                               names,
		"ls -aR OUT":                                names,
		"tree -a OUT":                               names,
		"du -a OUT":                                 names,
	} {
		for _, option := range []string{"once", "path_access_chat"} {
			t.Run(command+"/"+option, func(t *testing.T) {
				s := p.program(t, strings.ReplaceAll(command, "OUT", outside), "")
				if checkpoints := runCommandWithApprovals(t, s, option); len(checkpoints) != 1 {
					t.Errorf("%d approvals, want one for the folder", len(checkpoints))
				}
				want.require(t, s)
			})
		}
	}
	t.Run("a file named after the walk asks", func(t *testing.T) {
		s := p.program(t, strings.ReplaceAll("grep -rn alpha OUT/sub; ls OUT/sub/.env; cat OUT/sub/.env", "OUT", outside), "")
		if plans := allowEveryCard(t, s); len(plans) != 2 {
			t.Errorf("%d approvals, want one for the folder and one for the file's content: %v", len(plans), asked(plans))
		}
		if out := s.outcome(t, "program-1").Stdout; !strings.HasSuffix(out, "\nalpha\n") {
			t.Errorf("the allowed file was not read: %q", out)
		}
	})
}

// requireOnlyKeyFileWritten checks that a walk of the project asks nothing. A
// folder copy still asks before it writes a file into a folder of keys.
func requireOnlyKeyFileWritten(t *testing.T, command string, plans []wire.ApprovalPlan) {
	t.Helper()
	want := 0
	if strings.HasPrefix(command, "cp ") {
		want = 1
	}
	if len(plans) != want {
		t.Errorf("%d approvals in the project, want %d: %v", len(plans), want, asked(plans))
	}
	for _, plan := range plans {
		for _, change := range plan.Presentation.FileChanges {
			if !strings.HasSuffix(change.Path, "/.ssh/known") {
				t.Errorf("asked about %s", change.Path)
			}
		}
	}
}

// The same holds in the project, where an ordinary walk asks nothing.
func TestAWalkOfTheProjectLeavesOutSensitiveFiles(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	project := func(t *testing.T, command string) (string, *commandProgramSession) {
		folder, s := savedFolder(t, p, command, "")
		seedSensitive(t, filepath.Join(folder, "work"))
		return folder, s
	}
	content := foundFilesWalk{shows: []string{"b.txt"}, hides: []string{".env", "server.pem"}, leavesOut: true}
	names := foundFilesWalk{shows: []string{"b.txt", ".env", "server.pem", "known"}}
	for command, want := range map[string]foundFilesWalk{
		"grep -rn alpha work":                                          content,
		"rg -n --hidden -uu alpha work":                                content,
		"find work -type f -exec grep -H alpha {} +":                   content,
		"cp -r work copy; ls -aR copy":                                 content,
		"rm work/settings && tar -cf all.tar work; tar -tf all.tar":    content,
		"rm work/settings && zip -q -r all.zip work; unzip -l all.zip": content,
		"mkdir empty && diff -r work empty":                            {shows: []string{"a.txt"}, hides: []string{".env"}, leavesOut: true},
		"ls -aR work":                                                  names,
		"find work":                                                    names,
		"tree -a work":                                                 names,
		"ls -l work/.env work/sub/server.pem && stat work/.env && [ -f work/.env ]": {shows: []string{".env", "server.pem"}},
	} {
		t.Run(command, func(t *testing.T) {
			_, s := project(t, command)
			requireOnlyKeyFileWritten(t, command, allowEveryCard(t, s))
			want.require(t, s)
		})
	}
	// A next step that runs only after a complete copy does not run.
	for command, status := range map[string]int{"cp -r work kept": 1, "tar -cf kept work": 2, "zip -q -r kept work": 18, "grep -rn alpha work": 0} {
		t.Run(command+"/ends with its status", func(t *testing.T) {
			folder, s := project(t, command+" && rm -r work")
			testutil.FailErr(t, "drop the link", os.Remove(filepath.Join(folder, "work", "settings")))
			if plans := allowEveryCard(t, s); status != 0 {
				requireOnlyKeyFileWritten(t, command, plans)
			}
			foundFilesWalk{leavesOut: true}.require(t, s)
			if got := s.outcome(t, "program-1").Status; got != status {
				t.Errorf("status %d, want %d", got, status)
			}
			left := "alpha\n"
			if status == 0 {
				left = gone
			}
			requireFileState(t, filepath.Join(folder, "work", "sub", "server.pem"), left)
			if _, err := os.Stat(filepath.Join(folder, "kept")); status != 0 && err != nil && !strings.HasPrefix(command, "zip") {
				t.Errorf("the rest was not copied: %v", err)
			}
		})
	}
	t.Run("a file named for its content asks and is read", func(t *testing.T) {
		_, s := project(t, "grep -rn alpha work work/.env")
		if plans := allowEveryCard(t, s); len(plans) != 1 {
			t.Errorf("%d approvals, want one for the named file", len(plans))
		}
		foundFilesWalk{shows: []string{"work/.env:1:alpha"}, hides: []string{"server.pem"}, leavesOut: true}.require(t, s)
	})
	t.Run("a name that holds no secret asks nothing", func(t *testing.T) {
		folder, s := savedFolder(t, p, "cat chain.pem credentials/store.go; grep -rn CERTIFICATE .; grep -rn alpha credentials", "")
		certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("body")})
		testutil.FailErr(t, "seed the certificate", os.WriteFile(filepath.Join(folder, "chain.pem"), certificate, 0o644))
		testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(folder, "credentials"), 0o755))
		testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(folder, "credentials", "store.go"), []byte("alpha\n"), 0o644))
		if plans := allowEveryCard(t, s); len(plans) != 0 {
			t.Errorf("%d approvals, want none", len(plans))
		}
		foundFilesWalk{shows: []string{"chain.pem:1:", "credentials/store.go:1:alpha"}}.require(t, s)
	})
	for command, moved := range map[string]string{"rm -r work": "", "mv work moved": "moved"} {
		t.Run(command, func(t *testing.T) {
			folder, s := project(t, command)
			allowEveryCard(t, s)
			requireFileState(t, filepath.Join(folder, "work"), gone)
			if moved != "" {
				requireFileState(t, filepath.Join(folder, moved, "sub", ".env"), "alpha\n")
			}
		})
	}
}

// A command that changes a link's own name asks about that name. One that
// follows the link asks about the file it reaches.
func TestAQuestionFollowsWhatACommandTouches(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for name, link := range map[string]struct {
		target string
		asks   int
	}{
		"to a listed file":    {target: "work/.env", asks: 1},
		"to a file outside":   {target: "OUT/a.txt", asks: 1},
		"to an ordinary file": {target: "work/a.txt"},
		"to a missing file":   {target: "work/missing.txt"},
		"to a folder outside": {target: "OUT/sub"},
		"to a folder of keys": {target: "work/.ssh"},
	} {
		commands := map[string]int{"rm link": 0, "mv link moved": 0}
		if strings.HasSuffix(link.target, "a.txt") || strings.HasSuffix(link.target, ".env") {
			commands["cat link"], commands["echo beta > link"] = link.asks, link.asks
		}
		for command, cards := range commands {
			t.Run(name+"/"+command, func(t *testing.T) {
				outside := outsideWithFiles(t)
				folder, s := savedFolder(t, p, command, "")
				seedSensitive(t, filepath.Join(folder, "work"))
				target := filepath.Join(folder, link.target)
				if rest, ok := strings.CutPrefix(link.target, "OUT/"); ok {
					target = filepath.Join(outside, rest)
				}
				testutil.FailErr(t, "link", os.Symlink(target, filepath.Join(folder, "link")))
				if plans := allowEveryCard(t, s); len(plans) != cards {
					t.Errorf("%d approvals, want %d: %v", len(plans), cards, asked(plans))
				}
				if outcome := s.outcome(t, "program-1"); outcome.Status != 0 || outcome.StopCode != "" {
					t.Errorf("the allowed command did not work: %+v %+v", outcome, outcome.Refusal)
				}
				if _, isFile := commands["cat link"]; isFile {
					want := "alpha\n"
					if strings.HasPrefix(command, "echo") {
						want = "beta\n"
					}
					requireFileState(t, target, want)
				}
			})
		}
	}
}
