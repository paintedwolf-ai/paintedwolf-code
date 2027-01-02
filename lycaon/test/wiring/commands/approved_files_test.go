//go:build darwin || linux

package commands

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	savedFilesRule  = "3b0f5f0e-0c56-4a6b-9f39-6f2f7c1f3a11"
	savedFilesMild  = "8d1c2a77-51f3-4f0a-8b27-0f7a5f4c9b22"
	sedCommandRule  = "  - category: command\n    pattern: \"sed *\"\n    effect: ask\n"
	sedToolRule     = "  - category: tool\n    pattern: sed\n    effect: ask\n"
	tailCommandRule = "  - category: command\n    pattern: \"tail *\"\n    effect: ask\n"
	tailToolRule    = "  - category: tool\n    pattern: read\n    effect: ask\n"
	savedFilesPack  = "saved-files"
	savedFilesFirst = "saved/one"
)

// savedFolder is an attached folder of ordinary files. A detection rule asks
// about every action on a file below a folder named saved.
func savedFolder(t *testing.T, p *programHost, command, approvals string) (string, *commandProgramSession) {
	t.Helper()
	folder := outsideCommandFolder(t)
	for path, body := range map[string]string{
		"plain.txt": "alpha\n", "saved/one": "alpha\n", "saved/two": "alpha\nold\n", "a/saved/one": "alpha\n", "b/saved/one": "alpha\n",
		"edit.sed": "s/alpha/beta/\n", "both.sed": "w saved/two\n",
	} {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(folder, path)), 0o755))
		testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(folder, path), []byte(body), 0o644))
	}
	testutil.FailErr(t, "link a folder", os.Symlink("a", filepath.Join(folder, "current")))
	model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: "command", Args: map[string]any{"command": command}}}, FollowUpText: "Done.",
	}}})
	s := p.withClientAt(t, folder, model, wire.CreateSessionRequest{}, approvals)
	s.h.SeedProgress(t, t.Context(), s.session)
	return folder, s
}

func installSavedFilesRules(t *testing.T, s *commandProgramSession, levels map[string]string) {
	t.Helper()
	dir := filepath.Join(detectionpack.DevicePacksDir(filepath.Dir(s.h.DatabasePath())), savedFilesPack)
	testutil.FailErr(t, "clear rules", os.RemoveAll(dir))
	testutil.FailErr(t, "create rules", os.MkdirAll(filepath.Join(dir, "rules"), 0o700))
	files := map[string]string{"pack.yaml": "id: " + savedFilesPack + "\nlabel: Saved files\ndescription: Fixture rules for ordinary files.\n"}
	for id, level := range levels {
		files["rules/"+id+".yml"] = "title: Saved files " + level + "\nid: " + id + "\ndescription: d\n" +
			"logsource: {product: lycaon, service: tool_exec}\nlevel: " + level + "\ntags: [lycaon.effect.local, lycaon.effect.unrecoverable]\n" +
			"detection:\n  sel:\n    TargetFile|contains: '/saved/'\n  condition: sel\n"
	}
	for name, body := range files {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	s.h.Server.Admin.Scan.ReloadDetectionPacks(t.Context())
}

func folderFiles(t *testing.T, folder string) map[string]string {
	t.Helper()
	files := map[string]string{}
	testutil.FailErr(t, "read the folder", filepath.WalkDir(folder, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || strings.Contains(path, "/.") {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		body, err := os.ReadFile(path)
		rel, _ := filepath.Rel(folder, path)
		files[rel] = info.Mode().String() + "\n" + string(body)
		return err
	}))
	return files
}

// An approval holds for the files, the content and the rules it showed, as they
// were when it was asked. Whatever the action turns out to change beyond that is
// asked when it is known.
func TestAnApprovalHoldsForWhatItShowed(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	replace := func(path, body string) func(*testing.T, string) {
		return func(t *testing.T, folder string) {
			testutil.FailErr(t, "change "+path, os.WriteFile(filepath.Join(folder, path), []byte(body), 0o644))
		}
	}
	for name, tc := range map[string]struct {
		command   string
		approvals string
		fileRules bool
		whileOpen func(*testing.T, string)
		cards     int
		after     map[string]string
	}{
		"file rule, a file known when reached":        {command: `F=saved/two; sed -i 's/alpha/beta/' saved/one "$F"`, fileRules: true, cards: 1, after: map[string]string{"saved/one": "beta\n", "saved/two": "beta\nold\n"}},
		"command rule, a file known when reached":     {command: `F=saved/two; sed -i 's/alpha/beta/' saved/one "$F"`, approvals: sedCommandRule, cards: 1, after: map[string]string{"saved/one": "beta\n", "saved/two": "beta\nold\n"}},
		"tool rule, a file known when reached":        {command: `F=saved/two; sed -i 's/alpha/beta/' saved/one "$F"`, approvals: sedToolRule, cards: 1, after: map[string]string{"saved/one": "beta\n", "saved/two": "beta\nold\n"}},
		"tool rule, a later file known when reached":  {command: `sed -i 's/alpha/beta/' saved/one; for f in saved/t*; do sed -i 's/alpha/beta/' "$f"; done`, approvals: sedToolRule, cards: 2, after: map[string]string{"saved/one": "beta\n", "saved/two": "beta\nold\n"}},
		"command rule, a script writes a second file": {command: `sed -n -f both.sed saved/one`, approvals: sedCommandRule, cards: 1, after: map[string]string{"saved/two": "alpha\n"}},
		"tool rule, a script writes a second file":    {command: `sed -n -f both.sed saved/one`, approvals: sedToolRule, cards: 2, after: map[string]string{"saved/two": "alpha\n"}},
		"command rule and the rule on its file":       {command: `sed -i 's/alpha/beta/' saved/one`, approvals: sedCommandRule, fileRules: true, cards: 1, after: map[string]string{"saved/one": "beta\n"}},
		"tool rule, then the rule on its file":        {command: `sed -i 's/alpha/beta/' saved/one`, approvals: sedToolRule, fileRules: true, cards: 2, after: map[string]string{"saved/one": "beta\n"}},
		"file rule, a link to another folder": {command: `sed -i 's/alpha/beta/' current/saved/one`, fileRules: true, cards: 2, after: map[string]string{"a/saved/one": "alpha\n", "b/saved/one": "beta\n"}, whileOpen: func(t *testing.T, folder string) {
			testutil.FailErr(t, "drop the link", os.Remove(filepath.Join(folder, "current")))
			testutil.FailErr(t, "point the link elsewhere", os.Symlink("b", filepath.Join(folder, "current")))
		}},
		"file rule, another script":                         {command: `sed -i -f edit.sed saved/one`, fileRules: true, cards: 2, after: map[string]string{"saved/one": "gamma\n"}, whileOpen: replace("edit.sed", "s/alpha/gamma/\n")},
		"command rule, another script":                      {command: `sed -i -f edit.sed plain.txt`, approvals: sedCommandRule, cards: 2, after: map[string]string{"plain.txt": "gamma\n"}, whileOpen: replace("edit.sed", "s/alpha/gamma/\n")},
		"file rule, another content":                        {command: `sed -i 's/alpha/beta/' saved/one`, fileRules: true, cards: 2, after: map[string]string{"saved/one": "beta\nadded\n"}, whileOpen: replace(savedFilesFirst, "alpha\nadded\n")},
		"command rule, another content":                     {command: `sed -i 's/alpha/beta/' plain.txt`, approvals: sedCommandRule, cards: 2, after: map[string]string{"plain.txt": "beta\nadded\n"}, whileOpen: replace("plain.txt", "alpha\nadded\n")},
		"tool rule, another script":                         {command: `sed -i -f edit.sed plain.txt`, approvals: sedToolRule, cards: 2, after: map[string]string{"plain.txt": "gamma\n"}, whileOpen: replace("edit.sed", "s/alpha/gamma/\n")},
		"tool rule, another content":                        {command: `sed -i 's/alpha/beta/' plain.txt`, approvals: sedToolRule, cards: 2, after: map[string]string{"plain.txt": "beta\nadded\n"}, whileOpen: replace("plain.txt", "alpha\nadded\n")},
		"command rule, a log that grows":                    {command: `tail -n 1 plain.txt`, approvals: tailCommandRule, cards: 1, after: map[string]string{"plain.txt": "alpha\nadded\n"}, whileOpen: replace("plain.txt", "alpha\nadded\n")},
		"tool rule, a log that grows":                       {command: `tail -n 1 plain.txt`, approvals: tailToolRule, cards: 1, after: map[string]string{"plain.txt": "alpha\nadded\n"}, whileOpen: replace("plain.txt", "alpha\nadded\n")},
		"path rule, files the command puts into the folder": {command: `cp plain.txt edit.sed saved`, approvals: "  - category: path\n    pattern: \"saved/**\"\n    effect: ask\n", cards: 1, after: map[string]string{"saved/plain.txt": "alpha\n", "saved/edit.sed": "s/alpha/beta/\n"}},
		"file rule, two commands":                           {command: `sed -i 's/alpha/beta/' saved/one && sed -i 's/alpha/beta/' saved/two`, fileRules: true, cards: 2, after: map[string]string{"saved/one": "beta\n", "saved/two": "beta\nold\n"}},
		"command rule, two commands":                        {command: `sed -i 's/alpha/beta/' saved/one && sed -i 's/alpha/beta/' saved/two`, approvals: sedCommandRule, cards: 2, after: map[string]string{"saved/one": "beta\n", "saved/two": "beta\nold\n"}},
		"tool rule, two commands":                           {command: `sed -i 's/alpha/beta/' saved/one && sed -i 's/alpha/beta/' saved/two`, approvals: sedToolRule, cards: 1, after: map[string]string{"saved/one": "beta\n", "saved/two": "beta\nold\n"}},
		"tool rule, one file twice":                         {command: `for i in 1 2; do sed -i 's/a/b/' plain.txt; done`, approvals: sedToolRule, cards: 1, after: map[string]string{"plain.txt": "blphb\n"}},
		"file rule, remove two":                             {command: `rm saved/one saved/two`, fileRules: true, cards: 1, after: map[string]string{"saved/one": gone, "saved/two": gone}},
		"file rule, change two modes":                       {command: `chmod 600 saved/one saved/two`, fileRules: true, cards: 1, after: map[string]string{"saved/one": "mode 600", "saved/two": "mode 600"}},
		"file rule, compress two":                           {command: `gzip saved/one saved/two`, fileRules: true, cards: 1, after: map[string]string{"saved/one": gone, "saved/two": gone}},
		"file rule, a patch of two":                         {command: "patch -p0 <<'EOF'\n--- saved/one\n+++ saved/one\n@@ -1 +1 @@\n-alpha\n+beta\n--- saved/two\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-alpha\n-old\nEOF", fileRules: true, cards: 1, after: map[string]string{"saved/one": "beta\n", "saved/two": gone}},
		"file rule, date two":                               {command: `touch -d 2020-01-01 saved/one saved/two`, fileRules: true, cards: 1, after: map[string]string{"saved/one": "year 2020", "saved/two": "year 2020"}},
	} {
		t.Run(name, func(t *testing.T) {
			folder, s := savedFolder(t, p, tc.command, tc.approvals)
			levels := map[string]string{}
			if tc.fileRules {
				levels[savedFilesRule] = "high"
			}
			installSavedFilesRules(t, s, levels)
			var before map[string]string
			plans := answerEveryCard(t, s, false, func() {
				if before = folderFiles(t, folder); tc.whileOpen != nil {
					tc.whileOpen(t, folder)
					before = folderFiles(t, folder)
				}
			})
			var cards strings.Builder
			for _, plan := range plans {
				fmt.Fprintf(&cards, "%s | %s\n", plan.Presentation.Command, plan.Presentation.Impact)
				for _, target := range plan.Subject.Targets {
					fmt.Fprintf(&cards, "\t%s\n", target.Label)
				}
			}
			shown := cards.String()
			for path, now := range folderFiles(t, folder) {
				if before[path] != now && !strings.Contains(shown, path) {
					t.Errorf("%s changed and no approval named it", path)
				}
			}
			for path := range before {
				if _, err := os.Lstat(filepath.Join(folder, path)); err != nil && !strings.Contains(shown, path) {
					t.Errorf("%s was removed and no approval named it", path)
				}
			}
			for path, want := range tc.after {
				requireFileState(t, filepath.Join(folder, path), want)
			}
			if len(plans) != tc.cards {
				t.Errorf("%d approvals, want %d:\n%s", len(plans), tc.cards, shown)
			}
		})
	}
}

// A declined request leaves every file of the command as it was, also those
// before it that need no answer of their own.
func TestADeclinedBatchChangesNothing(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	folder, s := savedFolder(t, p, "rm plain.txt saved/one saved/two", "")
	installSavedFilesRules(t, s, map[string]string{savedFilesRule: "high"})
	before := folderFiles(t, folder)
	plans := answerEveryCard(t, s, true, func() {})
	if after := folderFiles(t, folder); len(plans) != 1 || !maps.Equal(before, after) {
		t.Fatalf("%d approvals, files left: %v", len(plans), slices.Sorted(maps.Keys(after)))
	}
}

// Quieting one rule for a chat leaves another rule on the same file asking.
func TestAQuietRuleLeavesAnotherAsking(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	_, s := savedFolder(t, p, "cp plain.txt saved/one", "")
	installSavedFilesRules(t, s, map[string]string{savedFilesRule: "critical", savedFilesMild: "high"})
	quiet := func(id string) {
		s.h.Server.Admin.Capabilities.Access.Gate.PutAskQuiet(hitl.AskQuiet{
			ChatSessionID: s.session, Key: string(wire.GateAuthorityMisuse) + ":" + savedFilesPack + "/" + id,
		}, 0)
	}
	quiet(savedFilesRule)
	if plans := allowEveryCard(t, s); len(plans) != 1 {
		t.Fatalf("%d approvals with one of two rules quiet, want 1", len(plans))
	}
}

// A card for several files names each one with what happens to it, and each
// choice opens exactly those: a file that was only read stays closed to writing.
func TestOneCardNamesAndOpensEveryFile(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for name, command := range map[string]string{
		"read first":  "sed -n -e 'r %[1]s' -e 'w %[2]s' %[1]s && sed -n -e 'r %[1]s' -e 'w %[2]s' %[1]s && sed -n -e 'r %[2]s' -e 'w %[1]s' %[2]s",
		"write first": "sed -n 'w %[2]s' %[1]s && sed -n 'w %[2]s' %[1]s && sed -n 'w %[1]s' %[2]s",
	} {
		for option, cards := range map[string]int{
			"decline": 1, "path_access_once": 2, "path_access_day": 2, "path_access_chat": 2, "path_access_project": 2, "path_access_device": 2,
		} {
			t.Run(name+"/"+option, func(t *testing.T) {
				outside := outsideCommandFolder(t)
				read, written := filepath.Join(outside, "read.txt"), filepath.Join(outside, "written.txt")
				testutil.FailErr(t, "seed the read file", os.WriteFile(read, []byte("alpha\n"), 0o644))
				testutil.FailErr(t, "seed the written file", os.WriteFile(written, []byte("old\n"), 0o644))
				s := p.program(t, fmt.Sprintf(command, read, written), "")
				answers := slices.Repeat([]string{option}, cards)
				plans := runCommandWithApprovals(t, s, answers...)
				first := plans[0].ToolApproval.Plan
				access := map[string]wire.ApprovalPathAccess{}
				for _, subject := range first.PathSubjects {
					access[subject.Path] = subject.Access
				}
				if want := map[string]wire.ApprovalPathAccess{read: wire.ApprovalPathAccessRead, written: wire.ApprovalPathAccessWrite}; !maps.Equal(access, want) {
					t.Errorf("the card asks about %v, want %v", access, want)
				}
				for _, reason := range []wire.ApprovalGate{wire.GateOutsideRootsRead, wire.GateOutsideRootsWrite} {
					if !slices.Contains(first.Reasons, reason) {
						t.Errorf("the card's reasons %v lack %s", first.Reasons, reason)
					}
				}
				want := "alpha\n"
				if option == "decline" {
					want = "old\n"
				}
				requireFileState(t, written, want)
			})
		}
	}
}

// A program that got every answer it asked for does its work: nothing the
// person just allowed is refused afterwards, or asked again. OUT is a folder
// outside the attached one, which holds a file, a folder and a file in that.
func TestNoApprovedProgramIsRefused(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for _, tc := range []struct {
		command string
		says    string
		after   map[string]string
	}{
		{command: "ls OUT", says: "a.txt"},
		{command: "ls -R OUT", says: "b.txt"},
		{command: "grep -rn alpha OUT", says: "b.txt"},
		{command: "rg -n alpha OUT", says: "b.txt"},
		{command: "find OUT -name '*.txt'", says: "b.txt"},
		{command: "find OUT -name '*.txt' -exec cat {} +", says: "alpha"},
		{command: "diff -r OUT/sub OUT/sub && echo same", says: "same"},
		{command: "du -s OUT", says: "OUT"},
		{command: "ls OUT; grep -rn alpha OUT; find OUT -name '*.txt'", says: "b.txt"},
		{command: "grep -rn alpha OUT && cat OUT/sub/b.txt", says: "alpha"},
		{command: "cd OUT && grep -rn alpha .", says: "b.txt"},
		{command: "cat < OUT/a.txt; cat OUT/a.txt; wc -l < OUT/a.txt", says: "alpha\nalpha\n"},
		{command: "grep -rn alpha OUT | cat - OUT/a.txt", says: "b.txt"},
		{command: "for f in a.txt sub/b.txt; do ls OUT; cat OUT/$f; done", says: "alpha"},
		{command: "rm -r OUT/sub", after: map[string]string{"sub/b.txt": gone, "a.txt": "alpha\n"}},
		{command: "mv OUT/sub OUT/moved", after: map[string]string{"sub": gone, "moved/b.txt": "alpha\n"}},
		{command: "mkdir -p OUT/new/deep && echo beta > OUT/new/deep/c.txt", after: map[string]string{"new/deep/c.txt": "beta\n"}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			outside := outsideWithFiles(t)
			_, s := savedFolder(t, p, strings.ReplaceAll(tc.command, "OUT", outside), "")
			plans := allowEveryCard(t, s)
			if len(plans) == 0 {
				t.Error("a folder outside was opened and nobody was asked")
			}
			requireNoReadAskedTwice(t, plans)
			outcome := s.outcome(t, "program-1")
			if outcome.State != "completed" || outcome.Status != 0 || outcome.StopCode != "" || outcome.Refusal != nil {
				t.Errorf("refused after %d answers: %+v %+v", len(plans), outcome, outcome.Refusal)
			}
			if says := strings.ReplaceAll(tc.says, "OUT", outside); !strings.Contains(outcome.Stdout, says) {
				t.Errorf("the output %q lacks %q", outcome.Stdout, says)
			}
			for path, want := range tc.after {
				requireFileState(t, filepath.Join(outside, path), want)
			}
		})
	}
}

// outsideWithFiles is a folder outside the attached one with two files.
func outsideWithFiles(t *testing.T) string {
	t.Helper()
	outside := outsideCommandFolder(t)
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Join(outside, "sub"), 0o755))
	for _, path := range []string{"a.txt", "sub/b.txt"} {
		testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(outside, path), []byte("alpha\n"), 0o644))
	}
	return outside
}

// asked lists what each approval was for.
func asked(plans []wire.ApprovalPlan) []string {
	lines := make([]string, len(plans))
	for i, plan := range plans {
		var files []string
		for _, subject := range plan.PathSubjects {
			files = append(files, subject.Path)
		}
		for _, change := range plan.Presentation.FileChanges {
			files = append(files, change.Operation+" "+change.Path)
		}
		lines[i] = fmt.Sprintf("%s %v (%v)", plan.Presentation.Command, files, plan.Reasons)
	}
	return lines
}

// requireNoReadAskedTwice checks that no question about reading names a place
// an earlier answer of the same program already opened.
func requireNoReadAskedTwice(t *testing.T, plans []wire.ApprovalPlan) {
	t.Helper()
	var opened []wire.ApprovalPathSubject
	for _, plan := range plans {
		for _, subject := range plan.PathSubjects {
			if subject.Access != "read" {
				continue
			}
			for _, before := range opened {
				if subject.Path == before.Path || before.Folder && strings.HasPrefix(subject.Path, before.Path+"/") {
					t.Errorf("asked to read %s after %s was allowed: %v", subject.Path, before.Path, asked(plans))
				}
			}
			opened = append(opened, subject)
		}
	}
}

// A yes to reading a folder ends where its card says: another place, a write
// and another call ask on their own. OUT is the folder, BESIDE its sibling.
func TestAProgramReadEndsWhereItsCardSays(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	receiver := uploadReceiver(t)
	for name, commands := range map[string][]string{
		"sending from it":   {"ls OUT; curl -sS -T OUT/a.txt " + receiver.URL},
		"a sibling folder":  {"ls OUT; ls BESIDE"},
		"a link out of it":  {"ls OUT; cat OUT/link"},
		"a write into it":   {"ls OUT; echo beta > OUT/a.txt"},
		"a removal from it": {"ls OUT; rm OUT/a.txt"},
		"the next call":     {"ls OUT", "cat OUT/a.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			s := programCalls(t, p, readsBesideALink(t), commands)
			allowReceiver(t, s, receiver)
			if plans := allowEveryCard(t, s); len(plans) != 2 {
				t.Errorf("%d approvals, want one for the folder and one for what it does not cover: %v", len(plans), asked(plans))
			}
		})
	}
	t.Run("a worker of the chat", func(t *testing.T) {
		s := programCalls(t, p, readsBesideALink(t), []string{"cat OUT/a.txt"})
		if plans := allowEveryCard(t, s); len(plans) != 1 {
			t.Fatalf("%d approvals for the chat, want 1", len(plans))
		}
		parent, err := s.h.Store.Sessions.Get(t.Context(), s.session)
		testutil.FailErr(t, "read chat", err)
		child, err := s.h.Store.Sessions.CreateChild(t.Context(), parent, wire.SpawnChildRequest{AgentType: "implementer", Prompt: "Read the file."})
		testutil.FailErr(t, "create worker", err)
		task := wire.WorkerTask{
			ID: "reading-worker", ParentSessionID: parent.ID, AgentType: "implementer", Prompt: "Read the file.", Brief: "Read the file.",
			Status: wire.WorkerStatusRunning, Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead}, CreatedAt: time.Now().UTC(),
		}
		testutil.FailErr(t, "complete the job", worker.ApplyEnqueueDefaults(&task, project.ProjectScope{ProjectID: s.project, WorkspacePath: s.dir}, worker.DefaultWorkersConfig()))
		_, err = s.h.Workers.Queue.Enqueue(t.Context(), task)
		testutil.FailErr(t, "enqueue the job", err)
		testutil.FailErr(t, "link the job", s.h.Workers.Queue.SetChildSessionID(t.Context(), task.ID, child.ID))
		of := *s
		of.session, of.jobID = child.ID, task.ID
		if plans := allowEveryCard(t, &of); len(plans) != 1 {
			t.Errorf("%d approvals for the worker, want its own", len(plans))
		}
	})
}

// readsBesideALink returns the folder and its sibling; the folder holds a link
// to a file in the sibling.
func readsBesideALink(t *testing.T) *strings.Replacer {
	t.Helper()
	outside, beside := outsideWithFiles(t), outsideWithFiles(t)
	testutil.FailErr(t, "link out of the folder", os.Symlink(filepath.Join(beside, "a.txt"), filepath.Join(outside, "link")))
	return strings.NewReplacer("OUT", outside, "BESIDE", beside)
}

// programCalls starts a chat whose one turn makes a call for each command.
func programCalls(t *testing.T, p *programHost, places *strings.Replacer, commands []string) *commandProgramSession {
	t.Helper()
	return programCallsUnder(t, p, places, commands, "")
}

// programCallsUnder is programCalls with the person's own approval rules.
func programCallsUnder(t *testing.T, p *programHost, places *strings.Replacer, commands []string, approvals string) *commandProgramSession {
	t.Helper()
	calls := make([]llm.MockToolCall, len(commands))
	for i, command := range commands {
		calls[i] = llm.MockToolCall{ID: fmt.Sprintf("program-%d", i+1), Name: "command", Args: map[string]any{"command": places.Replace(command)}}
	}
	model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", ToolCalls: calls, FollowUpText: "Done."}}})
	s := p.withClientAt(t, t.TempDir(), model, wire.CreateSessionRequest{}, approvals)
	s.h.SeedProgress(t, t.Context(), s.session)
	return s
}

// uploadReceiver accepts any request on this machine.
func uploadReceiver(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	t.Cleanup(server.Close)
	return server
}

func allowReceiver(t *testing.T, s *commandProgramSession, server *httptest.Server) {
	t.Helper()
	port := uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	if !grantLoopbackConnect(s.h, s.session, []uint16{port}, "receiver-"+s.session) {
		t.Fatal("the receiver was not allowed")
	}
}

// A yes to one sensitive file holds for exactly that file, for the commands of
// this program that only read. Anything else about it asks again.
func TestAnAnswerAboutASensitiveFileOpensThatFileForReading(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	receiver := uploadReceiver(t)
	for name, tc := range map[string]struct {
		commands []string
		cards    int
	}{
		"read again":                {[]string{"cat FILE; grep -c alpha FILE; wc -l FILE"}, 1},
		"read again in a loop":      {[]string{"for i in 1 2 3; do cat FILE; done"}, 1},
		"found by a walk":           {[]string{"cat FILE; grep -rn alpha DIR"}, 1},
		"a redirect":                {[]string{"cat < FILE; wc -l FILE"}, 1},
		"a redirect after it":       {[]string{"cat FILE; wc -l < FILE"}, 1},
		"a redirect that sends":     {[]string{"cat FILE; curl -sS -T - " + receiver.URL + " < FILE"}, 2},
		"a redirect into a file":    {[]string{"cat FILE; tee kept < FILE"}, 2},
		"a redirect of a group":     {[]string{"cat FILE; { wc -l; } < FILE"}, 2},
		"a redirect of a loop":      {[]string{"cat FILE; while read -r line; do echo x; done < FILE"}, 2},
		"a redirect of a function":  {[]string{"show() { wc -l; }; cat FILE; show < FILE"}, 2},
		"a group in a loop":         {[]string{"for i in 1 2 3; do { wc -l; } < FILE; done"}, 1},
		"another file in its place": {[]string{"cat FILE; mv DIR/other FILE; cat FILE"}, 2},
		"new content in its place":  {[]string{"cat FILE; sed -i s/alpha/beta/ FILE; cat FILE"}, 2},
		"another sensitive file":    {[]string{"cat FILE; cat DIR/server.pem"}, 2},
		"a change":                  {[]string{"cat FILE; echo beta >> FILE"}, 2},
		"sending":                   {[]string{"cat FILE; curl -sS -T FILE " + receiver.URL}, 2},
		"the next call":             {[]string{"cat FILE", "wc -l FILE"}, 2},
		"a name before its content": {[]string{"ls -l FILE; cat FILE"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := programCalls(t, p, strings.NewReplacer("FILE", "sub/.env", "DIR", "sub"), tc.commands)
			seedSensitive(t, s.dir)
			testutil.FailErr(t, "seed another file", os.WriteFile(filepath.Join(s.dir, "sub", "other"), []byte("other\n"), 0o600))
			allowReceiver(t, s, receiver)
			if plans := allowEveryCard(t, s); len(plans) != tc.cards {
				t.Errorf("%d approvals, want %d: %v", len(plans), tc.cards, asked(plans))
			}
			for i := range tc.commands {
				if outcome := s.outcome(t, fmt.Sprintf("program-%d", i+1)); outcome.Refusal != nil || outcome.StopCode != "" {
					t.Errorf("refused after its answers: %+v %+v", outcome, outcome.Refusal)
				}
			}
		})
	}
	t.Run("a redirect of a shadowing function is refused at parse time", func(t *testing.T) {
		s := programCalls(t, p, strings.NewReplacer("FILE", "sub/.env", "DIR", "sub"), []string{"cat() { wc -l; }; head -n 1 FILE; cat < FILE"})
		seedSensitive(t, s.dir)
		if plans := allowEveryCard(t, s); len(plans) != 0 {
			t.Errorf("%d approvals, want 0: %v", len(plans), asked(plans))
		}
		if !s.resultNames(t, "COMMAND_SYNTAX_UNSUPPORTED") {
			t.Errorf("expected COMMAND_SYNTAX_UNSUPPORTED refusal")
		}
	})
}

// An approved command that sends a file sends what the card showed.
func TestAChangedFileIsNotSentOnAnEarlierAnswer(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	receiver := uploadReceiver(t)
	for name, tc := range map[string]struct {
		whileOpen func(path string)
		cards     int
	}{
		"as shown": {func(string) {}, 1},
		"changed": {func(path string) {
			testutil.FailErr(t, "change the file", os.WriteFile(path, []byte("alpha\nadded\n"), 0o644))
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			folder, s := savedFolder(t, p, "curl -sS -T plain.txt "+receiver.URL, "  - category: command\n    pattern: \"curl *\"\n    effect: ask\n")
			allowReceiver(t, s, receiver)
			plans := answerEveryCard(t, s, false, func() { tc.whileOpen(filepath.Join(folder, "plain.txt")) })
			if len(plans) != tc.cards {
				t.Errorf("%d approvals, want %d: %v", len(plans), tc.cards, asked(plans))
			}
		})
	}
}

// readingCommands name their file last and read the same content from a redirect.
var readingCommands = []string{
	"tail -n 1", "cat", "head -n 1", "nl", "wc -l", "sort", "uniq", "cut -c 1", "tac", "rev", "od -c", "base64",
	"grep -c alpha", "sed -n 1p", "awk 1", "sha256sum", "md5sum",
}

// readingPlaces calls check for an ordinary and a sensitive file, in the project
// and outside. seed puts the files there once the project exists.
func readingPlaces(t *testing.T, check func(t *testing.T, place, folder, file string, seed func(project string))) {
	t.Helper()
	for _, name := range []string{"project", "outside"} {
		for _, file := range []string{"b.txt", ".env"} {
			t.Run(name+"/"+file, func(t *testing.T) {
				folder, seed := "sub", func(project string) { seedSensitive(t, project) }
				if name == "outside" {
					folder, file, seed = outsideCommandFolder(t), map[string]string{"b.txt": "a.txt", ".env": ".env"}[file], func(string) {}
					seedSensitive(t, folder)
				}
				check(t, name, folder, file, seed)
			})
		}
	}
}

// programSequence is a model that runs one program after another in one turn.
type programSequence struct {
	*llm.MockProvider
	mu       sync.Mutex
	programs []wire.ToolCall
}

func (m *programSequence) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if !slices.ContainsFunc(req.Tools, func(tool tools.ToolMeta) bool { return tool.Name == "command" }) {
		return m.MockProvider.Complete(ctx, req)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.programs) == 0 {
		return &modelcall.Completion{Content: "Done."}, nil
	}
	next := m.programs[0]
	m.programs = m.programs[1:]
	return &modelcall.Completion{ToolCalls: []wire.ToolCall{next}}, nil
}

func (m *programSequence) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	completion, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	chunks := make(chan modelcall.StreamChunk, 1)
	chunks <- modelcall.StreamChunk{Content: completion.Content, ToolCalls: completion.ToolCalls, Done: true}
	close(chunks)
	return chunks, nil
}

// cardsPerProgram runs each command as a program of its own in one chat and
// returns the approvals of each. A program that starts with ls gets the lasting
// answer, every other one is allowed once.
func cardsPerProgram(t *testing.T, p *programHost, commands []string, rule string, seed func(project string)) [][]wire.ApprovalPlan {
	t.Helper()
	model := &programSequence{MockProvider: llm.NewMockProvider(&llm.MockConfig{})}
	calls := map[string]int{}
	for i, command := range commands {
		id := fmt.Sprintf("program-%d", i+1)
		calls[id] = i
		model.programs = append(model.programs, wire.ToolCall{ID: id, Name: "command", Args: map[string]any{"command": command}})
	}
	s := p.withClientAt(t, t.TempDir(), model, wire.CreateSessionRequest{}, rule)
	s.h.SeedProgress(t, t.Context(), s.session)
	seed(s.dir)
	cards := make([][]wire.ApprovalPlan, len(commands))
	answerCards(t, s, func(call string, plan wire.ApprovalPlan) string {
		i, ok := calls[call]
		if !ok {
			t.Errorf("an approval belongs to no program: %q", call)
			return ""
		}
		cards[i] = append(cards[i], plan)
		if strings.HasPrefix(commands[i], "ls ") {
			return plan.RecommendedOptionID
		}
		return onceOptionID(plan)
	}, func() {})
	for call, i := range calls {
		if outcome := s.outcome(t, call); outcome.State != "completed" || outcome.Status != 0 || outcome.Refusal != nil {
			t.Errorf("%s did not run after its answers: %+v %+v", commands[i], outcome, outcome.Refusal)
		}
	}
	return cards
}

// A file behind "<" is read by the command it stands at, so it asks what the
// same file asks as an argument, whatever was answered before.
func TestARedirectAsksWhatTheCommandAsksForTheFile(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	same := func(t *testing.T, commands []string, cards [][]wire.ApprovalPlan, named int) {
		t.Helper()
		if len(cards[named]) != len(cards[named+1]) {
			t.Errorf("%q and %q ask differently:\n%v\n%v", commands[named], commands[named+1], asked(cards[named]), asked(cards[named+1]))
		}
	}
	for name, rule := range map[string]string{
		"no rule": "", "a rule on command": "  - category: tool\n    pattern: command\n    effect: ask\n",
		"a rule on read": tailToolRule, "a rule on tail": tailCommandRule,
	} {
		t.Run(name, func(t *testing.T) {
			readingPlaces(t, func(t *testing.T, place, folder, file string, seed func(string)) {
				path := filepath.Join(folder, file)
				named, redirected := "tail -n 1 "+path, "tail -n 1 < "+path
				commands := []string{
					named, redirected, "head -n 1 " + path + "; " + named, "head -n 1 " + path + "; " + redirected,
					"ls " + folder, named, redirected,
				}
				cards := cardsPerProgram(t, p, commands, rule, seed)
				for _, i := range []int{0, 2, 5} {
					same(t, commands, cards, i)
				}
				if rule == "" {
					for i, want := range map[int]bool{0: place == "outside" || file == ".env", 5: file == ".env"} {
						if got := len(cards[i]) == 1; got != want {
							t.Errorf("%q asked: %v", commands[i], asked(cards[i]))
						}
					}
				}
			})
		})
	}
	t.Run("every reading command", func(t *testing.T) {
		readingPlaces(t, func(t *testing.T, _, folder, file string, seed func(string)) {
			path := filepath.Join(folder, file)
			var commands []string
			for _, command := range readingCommands {
				commands = append(commands, command+" "+path, command+" < "+path)
			}
			cards := cardsPerProgram(t, p, commands, "", seed)
			for i := 0; i < len(commands); i += 2 {
				same(t, commands, cards, i)
			}
		})
	})
}

// A rule on the tool is answered once for the program, wherever a redirect stands.
func TestARuleOnAToolIsAnsweredOnceForItsRedirects(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for _, tool := range []string{"command", "read"} {
		for _, command := range []string{
			"tail -n 1 < sub/b.txt",
			"for i in 1 2 3; do tail -n 1 < sub/b.txt; done",
			"tail -n 1 sub/b.txt; { cat; } < sub/b.txt",
			"tail -n 1 sub/b.txt; while read -r line; do echo x; done < sub/b.txt",
		} {
			t.Run(tool+"/"+command, func(t *testing.T) {
				s := programCallsUnder(t, p, strings.NewReplacer(), []string{command}, "  - category: tool\n    pattern: "+tool+"\n    effect: ask\n")
				seedSensitive(t, s.dir)
				if plans := allowEveryCard(t, s); len(plans) != 1 {
					t.Errorf("%d approvals, want 1: %v", len(plans), asked(plans))
				}
			})
		}
	}
}

// A statement that may send asks when its input redirect names a file the first
// card did not show, and does not ask again when the first card already showed
// that file.
func TestMaySendRedirectAsksOnlyWhenUnshownOnFirstCard(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	const rule = "  - category: tool\n    pattern: command\n    effect: ask\n"
	t.Run("shown on first card", func(t *testing.T) {
		s := programCallsUnder(t, p, strings.NewReplacer(), []string{"{ cat; } < sub/b.txt"}, rule)
		seedSensitive(t, s.dir)
		if plans := allowEveryCard(t, s); len(plans) != 1 {
			t.Errorf("%d approvals, want 1: %v", len(plans), asked(plans))
		}
	})
	t.Run("unshown on first card", func(t *testing.T) {
		s := programCallsUnder(t, p, strings.NewReplacer(), []string{"f=sub/b.txt; { cat; } < \"$f\""}, rule)
		seedSensitive(t, s.dir)
		if plans := allowEveryCard(t, s); len(plans) != 2 {
			t.Errorf("%d approvals, want 2: %v", len(plans), asked(plans))
		}
	})
}

// What a card showed a command doing to a file opens nothing else about it to
// another command. The rule makes the first one ask in every case.
func TestAnAnswerGivesAnotherCommandOnlyWhatItsCardNamed(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	actions := map[string]string{
		"read": "cat FILE", "names": "stat FILE", "mode": "chmod 600 FILE", "write": "sed -i s/alpha/beta/ FILE",
	}
	for _, file := range []string{".env", "a.txt"} {
		for name, first := range actions {
			t.Run(file+"/"+name, func(t *testing.T) {
				folder := outsideCommandFolder(t)
				seedSensitive(t, folder)
				commands := []string{first}
				for other, second := range actions {
					if other != name {
						commands = append(commands, second, first+"; "+second)
					}
				}
				for i := range commands {
					commands[i] = strings.ReplaceAll(commands[i], "FILE", filepath.Join(folder, file))
				}
				word, _, _ := strings.Cut(first, " ")
				cards := cardsPerProgram(t, p, commands, "  - category: command\n    pattern: \""+word+" *\"\n    effect: ask\n", func(string) {})
				for i := 1; i < len(commands); i += 2 {
					if got, want := len(cards[i+1]), len(cards[0])+len(cards[i]); got != want {
						t.Errorf("%q asked %d times, want %d: %v", commands[i+1], got, want, asked(cards[i+1]))
					}
				}
			})
		}
	}
}
