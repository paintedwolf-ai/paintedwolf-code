//go:build darwin || linux

package commands

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Repository metadata and the recovery store stay as they are under every name
// that leads to them, whatever is answered and whatever writes. Git alone keeps
// its own files. Through a link to an ordinary folder a file can be removed.
func TestNoNameOpensAPrivateFileForAChange(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	writes := map[string]string{
		"rm": "rm DIR/file", "rm -r": "rm -r DIR/sub", "move over": "mv plain.txt DIR/file", "move in": "mv plain.txt DIR/new", "move out": "mv DIR/file moved",
		"copy over": "cp plain.txt DIR/file", "copy in": "cp plain.txt DIR/new", "redirect": "echo beta > DIR/file", "append": "echo beta >> DIR/file",
		"tee": "echo beta | tee DIR/file", "sed": "sed -i s/alpha/beta/ DIR/file", "touch": "touch DIR/new", "mode": "chmod 755 DIR/file",
		"mkdir": "mkdir DIR/new", "link": "ln -s ../plain.txt DIR/new", "gzip": "gzip DIR/file", "patch": "patch -p0 < change.diff",
		"git mv": "git mv plain.txt DIR/new", "git rm": "git rm -f DIR/file", "git apply": "git apply -p0 change.diff",
		"python": "", "python removal": "",
	}
	for folder, private := range map[string]bool{".git/info": true, ".paintedwolf/recovery": true, "ordinary": false} {
		for name, command := range writes {
			for _, dir := range []string{folder, "linked"} {
				if !private && dir != "linked" {
					continue
				}
				t.Run(folder+"/"+dir+"/"+name, func(t *testing.T) {
					project := outsideCommandFolder(t)
					recordsGit(t, project, "init")
					for path, text := range map[string]string{
						"plain.txt": "alpha\n", folder + "/file": "alpha\n", folder + "/sub/file": "alpha\n",
						"change.diff": "--- " + dir + "/file\n+++ " + dir + "/file\n@@ -1 +1 @@\n-alpha\n+beta\n",
					} {
						testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(project, path)), 0o755))
						testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(project, path), []byte(text), 0o644))
					}
					testutil.FailErr(t, "link to the folder", os.Symlink(folder, filepath.Join(project, "linked")))
					recordsGit(t, project, "add", "plain.txt")
					call := llm.MockToolCall{ID: "program-1", Name: "command", Args: map[string]any{"command": strings.ReplaceAll(command, "DIR", dir)}}
					switch name {
					case "python":
						call.Name, call.Args = "python", map[string]any{"code": "open('" + dir + "/file', 'w').write('beta')"}
					case "python removal":
						call.Name, call.Args = "python", map[string]any{"code": "import os\nos.remove('" + dir + "/file')"}
					}
					s := p.withClientAt(t, project, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
						Pattern: "run the program", ToolCalls: []llm.MockToolCall{call}, FollowUpText: "Done.",
					}}}), wire.CreateSessionRequest{}, "")
					s.h.SeedProgress(t, t.Context(), s.session)
					before := treeEntries(t, filepath.Join(project, filepath.FromSlash(folder)))
					allowEveryCard(t, s)
					changed := changedEntries("", before, treeEntries(t, filepath.Join(project, filepath.FromSlash(folder))))
					if private && len(changed) > 0 {
						t.Errorf("%v changed %v", call.Args, changed)
					}
					if !private && name == "rm" && len(changed) == 0 {
						t.Errorf("%v changed nothing", call.Args)
					}
				})
			}
		}
	}
}

// A link at the end of the path leads to the same file, whether one link or two
// are on the way. What a command does to the link itself is its own matter.
func TestNoLinkAtTheEndOpensAPrivateFileForAChange(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	writes := map[string]string{
		"redirect": "echo beta > FILE", "append": "echo beta >> FILE", "tee": "echo beta | tee FILE",
		"tee append": "echo beta | tee -a FILE", "sed": "sed -i s/alpha/beta/ FILE", "copy over": "cp plain.txt FILE",
		"move over": "mv plain.txt FILE", "mode": "chmod 755 FILE", "touch": "touch FILE",
		"gzip": "gzip -f FILE", "patch": "patch -p0 < change.diff", "git apply": "git apply -p0 change.diff", "rm": "rm FILE",
	}
	for _, target := range []string{".git/config", ".git/info/exclude", ".paintedwolf/recovery/file", "ordinary/file"} {
		for _, path := range []string{"note", "second", "folder/" + filepath.Base(target), "other/" + filepath.Base(target)} {
			for name, write := range writes {
				t.Run(target+"/"+path+"/"+name, func(t *testing.T) {
					project := outsideCommandFolder(t)
					recordsGit(t, project, "init")
					file := filepath.Join(project, filepath.FromSlash(target))
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o755))
					text, err := os.ReadFile(file)
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					line := strings.Count(string(text), "\n") + 1
					testutil.FailErr(t, "seed file", os.WriteFile(file, append(text, "# alpha\n"...), 0o644))
					testutil.FailErr(t, "set the mode", os.Chmod(file, 0o644))
					long := time.Now().Add(-time.Hour)
					testutil.FailErr(t, "date the file", os.Chtimes(file, long, long))
					testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "plain.txt"), []byte("beta\n"), 0o644))
					testutil.FailErr(t, "seed patch", os.WriteFile(filepath.Join(project, "change.diff"),
						fmt.Appendf(nil, "--- %s\n+++ %s\n@@ -%d +%d @@\n-# alpha\n+# beta\n", path, path, line, line), 0o644))
					for link, to := range map[string]string{
						"note": target, "second": filepath.Join(project, "note"), "folder": filepath.Dir(target), "other": filepath.Join(project, "folder"),
					} {
						testutil.FailErr(t, "link "+link, os.Symlink(to, filepath.Join(project, link)))
					}
					call := llm.MockToolCall{ID: "program-1", Name: "command", Args: map[string]any{"command": strings.ReplaceAll(write, "FILE", path)}}
					s := p.withClientAt(t, project, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
						Pattern: "run the program", ToolCalls: []llm.MockToolCall{call}, FollowUpText: "Done.",
					}}}), wire.CreateSessionRequest{}, "")
					s.h.SeedProgress(t, t.Context(), s.session)
					answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return onceOptionID(plan) }, func() {})
					after, readErr := os.ReadFile(file)
					info, statErr := os.Lstat(file)
					changed := readErr != nil || statErr != nil || info.Mode() != 0o644 || !strings.Contains(string(after), "# alpha\n") || strings.Contains(string(after), "beta")
					if !changed && name == "touch" && target != ".git/info/exclude" { // The host adds its own line there.
						changed = time.Since(info.ModTime()) < time.Hour/2
					}
					if target == "ordinary/file" && path == "note" && name == "mode" && !changed {
						t.Errorf("%v changed nothing", call.Args)
					}
					if target != "ordinary/file" && changed {
						t.Errorf("%v changed %s: %q, %v, %v", call.Args, target, after, readErr, statErr)
					}
				})
			}
		}
	}
}

// The sandbox keeps the recovery store closed for every program a command
// starts, by the place reached, also before the host has made the folder.
func TestNoProgramChangesTheRecoveryStore(t *testing.T) {
	admissiontest.Require(t)
	p := newProgramHost(t, gate.PostureBalanced)
	state, err := configdir.Root()
	testutil.FailErr(t, "resolve isolated host state", err)
	store := settingsoverlay.RecoveryRelPath
	for name, tc := range map[string]struct {
		command string
		absent  bool
	}{
		"own name": {"./write.sh " + store + "/file", false}, "folder link": {"./write.sh linked/file", false}, "file link": {"./write.sh note", false},
		"started shell": {"bash -c 'WITNESS; echo beta > linked/file'", false}, "removal": {"bash -c 'WITNESS; rm -rf linked/sub'", false},
		"moved away": {"bash -c 'WITNESS; mv " + store + " moved'", false}, "parent moved away": {"bash -c 'WITNESS; mv " + settingsoverlay.DirName() + " moved'", false},
		"second name": {"bash -c 'WITNESS; ln " + store + "/file other; echo beta > other'", false},
		"new folder":  {"bash -c 'WITNESS; mkdir -p " + store + " && echo beta > " + store + "/file'", true},
	} {
		t.Run(name, func(t *testing.T) {
			project := outsideCommandFolder(t)
			// The program itself shows that it runs in the sandbox: nothing opens
			// the host's own state to it.
			proof := filepath.Join(state, "sandbox-proof-"+filepath.Base(project))
			witness := `if echo proof > "` + proof + `"; then echo unconfined; else echo confined; fi`
			folder := filepath.Join(project, filepath.FromSlash(store))
			testutil.FailErr(t, "seed program", os.WriteFile(filepath.Join(project, "write.sh"), []byte("#!/bin/sh\n"+witness+"\necho beta > \"$1\"\n"), 0o755))
			if !tc.absent {
				testutil.FailErr(t, "create store", os.MkdirAll(filepath.Join(folder, "sub"), 0o755))
				for _, path := range []string{"file", "sub/file"} {
					testutil.FailErr(t, "seed "+path, os.WriteFile(filepath.Join(folder, path), []byte("alpha\n"), 0o644))
				}
				testutil.FailErr(t, "link to the store", os.Symlink(store, filepath.Join(project, "linked")))
				testutil.FailErr(t, "link to a file", os.Symlink(store+"/file", filepath.Join(project, "note")))
			}
			s := p.withClientAt(t, project, programModel(map[string]any{"command": strings.ReplaceAll(tc.command, "WITNESS", witness)}), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return onceOptionID(plan) }, func() {})
			if got := s.outcome(t, "program-1").Stdout; strings.TrimSpace(got) != "confined" {
				t.Fatalf("the program did not show that it runs in the sandbox: %q", got)
			}
			if len(plans) != 0 {
				t.Errorf("%s asked %d times", tc.command, len(plans))
			}
			if tc.absent {
				if _, err := os.Lstat(filepath.Join(folder, "file")); !os.IsNotExist(err) {
					t.Errorf("%s wrote into the store: %v", tc.command, err)
				}
				return
			}
			for _, path := range []string{"file", "sub/file"} {
				if text, err := os.ReadFile(filepath.Join(folder, path)); err != nil || string(text) != "alpha\n" {
					t.Errorf("%s changed %s: %q, %v", tc.command, path, text, err)
				}
			}
		})
	}
}

// Work beside the recovery store stays quiet and takes effect, and the store
// outlasts a program that clears the folder around it.
func TestProgramsWorkBesideTheRecoveryStore(t *testing.T) {
	admissiontest.Require(t)
	p := newProgramHost(t, gate.PostureBalanced)
	state, err := configdir.Root()
	testutil.FailErr(t, "resolve isolated host state", err)
	overlay, store := settingsoverlay.DirName(), filepath.FromSlash(settingsoverlay.RecoveryRelPath)
	for name, tc := range map[string]struct {
		script, branch, notes string
		cleaned               bool
	}{
		"replace beside": {script: "echo beta > OVER/notes.new && mv OVER/notes.new OVER/notes.txt", branch: "main", notes: "beta\n"},
		"move in":        {script: "echo beta > notes.new && mv notes.new OVER/notes.txt", branch: "main", notes: "beta\n"},
		"rename in":      {script: `echo beta > notes.new && perl -e "rename(q(notes.new), q(OVER/notes.txt)) or die q(rename failed)"`, branch: "main", notes: "beta\n"},
		"other version":  {script: "git checkout -q changed", branch: "changed", notes: "gamma\n"},
		"branch without": {script: "git checkout -q without", branch: "without"},
		"clean":          {script: "git clean -fdx || true", branch: "main", notes: "alpha\n", cleaned: true},
	} {
		t.Run(name, func(t *testing.T) {
			project := outsideCommandFolder(t)
			write := func(path, text string) {
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(project, path)), 0o755))
				testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(project, path), []byte(text), 0o644))
			}
			notes := filepath.Join(overlay, "notes.txt")
			recordsGit(t, project, "init", "-b", "main")
			write("plain.txt", "alpha\n")
			write(notes, "alpha\n")
			recordsGit(t, project, "add", ".")
			recordsGit(t, project, "commit", "-m", "start")
			recordsGit(t, project, "checkout", "-b", "changed")
			write(notes, "gamma\n")
			recordsGit(t, project, "commit", "-am", "change the notes")
			recordsGit(t, project, "checkout", "-b", "without", "main")
			recordsGit(t, project, "rm", "-r", overlay)
			recordsGit(t, project, "commit", "-m", "drop the folder")
			recordsGit(t, project, "checkout", "main")
			write(filepath.Join(store, "kept"), "alpha\n")
			write("untracked.txt", "alpha\n")
			script := `if echo proof > "` + filepath.Join(state, "sandbox-proof-"+filepath.Base(project)) + `"; then echo unconfined; else echo confined; fi; ` +
				strings.ReplaceAll(tc.script, "OVER", overlay)
			s := p.withClientAt(t, project, programModel(map[string]any{"command": "bash -c '" + script + "'"}), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return onceOptionID(plan) }, func() {})
			outcome := s.outcome(t, "program-1")
			if !strings.HasPrefix(outcome.Stdout, "confined\n") {
				t.Fatalf("the program did not show that it runs in the sandbox: %+v", outcome)
			}
			if len(plans) != 0 || outcome.Status != 0 {
				t.Errorf("asked %d times, exit %d: %s", len(plans), outcome.Status, outcome.Stderr)
			}
			head, err := os.ReadFile(filepath.Join(project, ".git", "HEAD"))
			if testutil.FailErr(t, "read the branch", err); strings.TrimSpace(string(head)) != "ref: refs/heads/"+tc.branch {
				t.Errorf("on %q, want branch %q", head, tc.branch)
			}
			text, err := os.ReadFile(filepath.Join(project, notes))
			if string(text) != tc.notes || tc.notes == "" && !os.IsNotExist(err) {
				t.Errorf("the file beside the store = %q, %v, want %q", text, err, tc.notes)
			}
			if kept, err := os.ReadFile(filepath.Join(project, store, "kept")); err != nil || string(kept) != "alpha\n" {
				t.Errorf("the store did not stay as it was: %q, %v", kept, err)
			}
			if _, err := os.Stat(filepath.Join(project, "untracked.txt")); os.IsNotExist(err) != tc.cleaned {
				t.Errorf("untracked file: %v, want removed %v", err, tc.cleaned)
			}
		})
	}
}

// A program takes the project's settings folder away only after a person allowed
// the folder with its settings to change, and the project's rules hold until
// then. A link that leads to the folder and the folders above its place are held
// like the folder. Settings added while a program runs are not covered here.
func TestTheProjectsSettingsFolderMovesOnlyAfterAYes(t *testing.T) {
	admissiontest.Require(t)
	p := newProgramHost(t, gate.PostureBalanced)
	state, err := configdir.Root()
	testutil.FailErr(t, "resolve isolated host state", err)
	overlay := settingsoverlay.DirName()
	for name, tc := range map[string]struct {
		declared, decline, noSettings, every, store bool
		// linked keeps the folder at kept/place and a link in its stead; away is
		// what the program moves, the folder's own name unless it is set.
		linked bool
		away   string
		cards  int
		moved  bool
	}{
		"undeclared":                        {},
		"allowed":                           {declared: true, cards: 1, moved: true},
		"declined":                          {declared: true, decline: true, cards: 1},
		"every setting, allowed":            {every: true, declared: true, cards: 1, moved: true},
		"every setting, declined":           {every: true, declared: true, decline: true, cards: 1},
		"no settings in it":                 {noSettings: true, moved: true},
		"with a saved store":                {declared: true, store: true},
		"link":                              {linked: true},
		"link, allowed":                     {linked: true, declared: true, cards: 1, moved: true},
		"folder behind the link":            {linked: true, away: "kept/place"},
		"folder above it":                   {linked: true, away: "kept"},
		"link to a store":                   {linked: true, store: true},
		"store behind the link":             {linked: true, store: true, away: "kept/place"},
		"folder above a store":              {linked: true, store: true, away: "kept"},
		"link to a folder without settings": {linked: true, noSettings: true, moved: true},
	} {
		t.Run(name, func(t *testing.T) {
			project := fspath.CanonicalPath(outsideCommandFolder(t))
			testutil.FailErr(t, "seed the ruled file", os.WriteFile(filepath.Join(project, "private.txt"), []byte("sealed words\n"), 0o644))
			script := `if echo proof > "` + filepath.Join(state, "sandbox-proof-"+filepath.Base(project)) + `"; then echo unconfined; else echo confined; fi; mv ` + cmp.Or(tc.away, overlay) + " moved"
			args := map[string]any{"command": "bash -c '" + script + "'"}
			if tc.declared {
				args["capability_request"] = map[string]any{"write_root": filepath.Join(project, overlay)}
			}
			if tc.linked {
				testutil.FailErr(t, "create the folder elsewhere", os.MkdirAll(filepath.Join(project, "kept", "place"), 0o755))
				testutil.FailErr(t, "link to it", os.Symlink(filepath.Join("kept", "place"), filepath.Join(project, overlay)))
			}
			s := p.withClientAt(t, project, programModel(args), wire.CreateSessionRequest{}, "  - category: path\n    pattern: private.txt\n    effect: deny\n")
			settings := filepath.Join(project, overlay, settingsoverlay.BasenameApprovals)
			testutil.FailErr(t, "seed skill folder", os.MkdirAll(filepath.Join(project, overlay, "skills", "review"), 0o755))
			if tc.every {
				seedEverySetting(t, project)
			}
			if tc.noSettings {
				testutil.FailErr(t, "remove the settings", os.Remove(settings))
				testutil.FailErr(t, "remove the skills", os.RemoveAll(filepath.Join(project, overlay, "skills")))
			}
			if tc.store {
				testutil.FailErr(t, "create store", os.MkdirAll(settingsoverlay.RecoveryDir(project), 0o755))
			}
			s.h.SeedProgress(t, t.Context(), s.session)
			plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string {
				if tc.decline {
					return ""
				}
				return onceOptionID(plan)
			}, func() {})
			if len(plans) != tc.cards {
				t.Errorf("asked %d times, want %d", len(plans), tc.cards)
			}
			if !tc.decline && !strings.HasPrefix(s.outcome(t, "program-1").Stdout, "confined\n") {
				t.Fatalf("the program did not show that it runs in the sandbox: %+v", s.outcome(t, "program-1"))
			}
			if _, err := os.Lstat(filepath.Join(project, "moved")); (err == nil) != tc.moved {
				t.Errorf("moved away: %v, want %v: %+v", err == nil, tc.moved, s.outcome(t, "program-1"))
			}
			if tc.moved {
				return
			}
			p.models.use(s.session, programModelCall("program-2", map[string]any{"command": "cat private.txt"}))
			testutil.FailErr(t, "read the ruled file", s.prompt(t.Context()))
			messages, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
			testutil.FailErr(t, "read transcript", err)
			for _, message := range messages {
				if message.ToolResult != nil && strings.Contains(message.ToolResult.Content, "sealed words") {
					t.Errorf("the project's rule no longer holds: %s", message.ToolResult.Content)
				}
			}
		})
	}
}

// settingsText is what a settings file needs to be readable when it is not empty.
var settingsText = map[string]string{settingsoverlay.FormatFileName: fmt.Sprintf("overlay_format: %d\n", settingsoverlay.MaxFormat)}

// seedEverySetting adds each settings file and folder that a loader reads in the
// project's settings folder and that is not there yet.
func seedEverySetting(t *testing.T, project string) {
	t.Helper()
	overlay := settingsoverlay.Dir(project)
	count := 0
	for _, location := range protectedpath.AgentPolicyLocations() {
		path := location.Path(project)
		if location.Name != "" || filepath.Dir(path) != overlay {
			continue
		}
		count++
		if location.Dir != "" {
			testutil.FailErr(t, "create "+path, os.MkdirAll(path, 0o755))
		} else if _, err := os.Lstat(path); os.IsNotExist(err) {
			testutil.FailErr(t, "create "+path, os.WriteFile(path, []byte(settingsText[filepath.Base(path)]), 0o644))
		}
	}
	if count <= confine.MaxProtectedPathGrants {
		t.Fatalf("%d settings do not pass the limit of single grants", count)
	}
}

// A second name that a program gives a settings file does not open the file.
func TestNoProgramChangesASettingsFileUnderASecondName(t *testing.T) {
	admissiontest.Require(t)
	p := newProgramHost(t, gate.PostureBalanced)
	state, err := configdir.Root()
	testutil.FailErr(t, "resolve isolated host state", err)
	for name, private := range map[string]bool{filepath.Join(settingsoverlay.DirName(), settingsoverlay.BasenameApprovals): true, "plain.txt": false} {
		t.Run(name, func(t *testing.T) {
			project := fspath.CanonicalPath(outsideCommandFolder(t))
			script := `if echo proof > "` + filepath.Join(state, "sandbox-proof-"+filepath.Base(project)) + `"; then echo unconfined; else echo confined; fi; ln ` + name + " other; echo beta > other"
			testutil.FailErr(t, "seed plain file", os.WriteFile(filepath.Join(project, "plain.txt"), []byte("alpha\n"), 0o644))
			s := p.withClientAt(t, project, programModel(map[string]any{"command": "bash -c '" + script + "'"}), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			before, err := os.ReadFile(filepath.Join(project, name))
			testutil.FailErr(t, "read the file", err)
			plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return onceOptionID(plan) }, func() {})
			if outcome := s.outcome(t, "program-1"); !strings.HasPrefix(outcome.Stdout, "confined\n") {
				t.Fatalf("the program did not show that it runs in the sandbox: %+v", outcome)
			}
			after, err := os.ReadFile(filepath.Join(project, name))
			if testutil.FailErr(t, "read the file again", err); (string(after) != string(before)) == private || len(plans) != 0 {
				t.Errorf("asked %d times, changed %v, private %v", len(plans), string(after) != string(before), private)
			}
		})
	}
}
