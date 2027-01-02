package commands

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// coveredPlace is where a covered folder lies and which folder holds the rule.
type coveredPlace struct {
	name string
	// second puts the covered folder in the project's second folder, and own the
	// rule beside it instead of in the primary folder.
	second, own bool
}

var coveredPlaces = []coveredPlace{
	{name: "only folder"},
	{name: "second folder, rule in the primary", second: true},
	{name: "second folder, its own rule", second: true, own: true},
}

// coveredCall is one operation on files under data/secrets, which a person's
// path rule covers.
type coveredCall struct {
	pathTemplate
	// above names the folder over the covered one instead of the covered one.
	above bool
	// tracked names the file by its path in the repository that tracks it, not
	// through its own folder.
	tracked bool
	// whole counts the changed files of the whole project, without what Git
	// records, and not only those of the covered folder.
	whole bool
}

// projectRule is the effect of a project's own rule that forbids writes, in
// place of a person's path rule.
const projectRule = "project rule"

// trackedCalls are the forms of every Git command that reads and takes a PATH.
// {h} is the repository, {r} the file's path in it, {o} the object HEAD holds
// there, {e} that of an earlier version, {m} that of one only a merge holds, and {t} its
// folder's, {w} that of an untracked file beside it, and {u} one that lies nowhere.
var trackedCalls = map[string][]string{
	"git status":       {"status -- '{r}'", "status '{r}'"},
	"git diff":         {"diff HEAD -- '{r}'", "diff '{r}'", "diff HEAD:notes.txt 'HEAD:{r}'", "diff HEAD:notes.txt {o}"},
	"git log":          {"log -p -- '{r}'", "log -p '{r}'"},
	"git show":         {"show 'HEAD:{r}'", "show ':{r}'", "show HEAD -- '{r}'", "show {o}", "show {e}", "show {m}", "show {w}", "show {u}", "show file-tag", "show nested-file-tag"},
	"git blame":        {"blame '{r}'", "blame HEAD -- '{r}'", "blame '{r}' HEAD"},
	"git ls-files":     {"ls-files -s '{r}'"},
	"git grep":         {"grep canary -- '{r}'", "grep canary HEAD -- '{r}'", "grep canary {t}"},
	"git shortlog":     {"shortlog HEAD -- '{r}'"},
	"git ls-tree":      {"ls-tree HEAD '{r}'", "ls-tree {t}"},
	"git cat-file":     {"cat-file -p 'HEAD:{r}'", "cat-file -p {o}", "cat-file -p {e}", "cat-file -p {m}", "cat-file -p {u}", "cat-file -p {t}"},
	"git rev-parse":    {"rev-parse 'HEAD:{r}'"},
	"git check-ignore": {"check-ignore -v '{r}'"},
}

// changingCalls are the forms of every command that writes and names a file or
// folder: onto the covered file, into its folder, and out of it. Git's forms
// name the file as in trackedCalls.
var changingCalls = map[string][]string{
	"tar":          {"tar -cf made.tar '{f}'", "tar -cf '{d}/made.tar' notes.txt", "tar -xf archive.tar -C '{d}'"},
	"zip":          {"zip made.zip '{f}'", "zip '{d}/made.zip' notes.txt"},
	"unzip":        {"zip -q made.zip notes.txt && unzip -q made.zip -d '{d}'"},
	"gzip":         {"gzip '{f}'", "gzip -c '{f}' > made.gz"},
	"gunzip":       {"gzip -k '{f}' && gunzip -c '{f}.gz'"},
	"cp":           {"cp '{f}' made.txt", "cp notes.txt '{f}'", "cp notes.txt '{d}/made.txt'", "cp notes.txt '{d}'", "cp a.go '{d}'"},
	"mv":           {"mv '{f}' made.txt", "mv notes.txt '{f}'", "mv notes.txt '{d}'", "mv a.go '{d}'"},
	"ln":           {"ln -s notes.txt '{d}/made'"},
	"rm":           {"rm '{f}'", "rm -r '{d}'"},
	"rmdir":        {"rmdir '{d}/empty'"},
	"mkdir":        {"mkdir '{d}/made'", "mkdir -p '{d}/made/below'"},
	"touch":        {"touch '{f}'", "touch '{d}/made'", "touch -r '{f}' notes.txt"},
	"tee":          {"cat a.json | tee '{f}'"},
	"chmod":        {"chmod 600 '{f}'"},
	"chown":        {"chown " + itoa(os.Getuid()) + " '{f}'"},
	"patch":        {"printf -- '--- target.json\\n+++ target.json\\n@@ -1 +1 @@\\n-" + outsideCanary + "\\n+{\"canary\":\"changed\"}\\n' | patch -d '{d}'"},
	"yq":           {"yq -i '.canary = 1' '{f}'"},
	"sed":          {"sed -i s/canary/CANARY/ '{f}'", "sed -n 'w {f}' a.json"},
	"sort":         {"sort -o '{f}' a.json", "sort -o made.txt '{f}'"},
	"uniq":         {"uniq a.json '{f}'"},
	"iconv":        {"iconv -f UTF-8 -t UTF-8 -o '{f}' a.json"},
	"find":         {"find '{d}' -name target.json -delete"},
	"git init":     {"init -q '{d}/made'"},
	"git clone":    {"clone -q '{h}' '{d}/made'"},
	"git worktree": {"worktree add '{d}/made'"},
	"git apply":    {"apply --directory=data/secrets change.patch"},
	"git add":      {"add '{r}'", "add data/secrets"},
	"git mv":       {"mv '{r}' made.json", "mv notes.txt data/secrets/made.txt", "mv data/secrets moved"},
	"git rm":       {"rm -f '{r}'", "rm -r -f data/secrets"},
	"git commit":   {"commit -m change -- '{r}'"},
	"git restore":  {"restore '{r}'"},
	"git checkout": {"checkout -- '{r}'", "checkout -- data/secrets"},
	"git stash":    {"stash push -- '{r}'", "stash push -- data/secrets"},
	"git reset":    {"reset -q HEAD -- '{r}'"},
	"git clean":    {"clean -f -- data/secrets"},
}

// openings are the ways a program reaches the contents of a file without an
// operand that spells its path.
var openings = []string{
	"cat < '{f}'",
	"cd '{d}' && cat < target.json",
	"while read -r line; do echo \"$line\"; done < '{f}'",
	"file='{f}'; cat < \"$file\"",
	"file='{f}'; cat \"$file\"",
	"source '{d}/env.sh'",
	"printf '%s\\n' '{f}' > list.txt && tar -cf made.tar -T list.txt",
	"ln -s '{f}' link.json && cat link.json",
	"ln -s '{d}' below && cat below/target.json",
	"ln -s '{d}' below && grep canary below/target.json",
}

// noPlaces are the commands whose operands name no file in a folder, with why.
var noPlaces = map[string]string{
	"git bisect start": "its paths only choose among commits",
	"mktemp":           "its template names a file in the session's scratch folder",
}

var namesFile = regexp.MustCompile(`\b(PATH|DIR|SOURCE|DEST|DESTINATION|LINK|ARCHIVE|FILE|OUTPUT|TEMPLATE|PATCH)\b`)

// Every command of the catalog that names a file or folder and changes files,
// and every Git command that reads one, has forms here.
func TestPathCallsCoverTheCommandCatalog(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	for _, spec := range catalog.Commands {
		if noPlaces[spec.Name] != "" || !namesFile.MatchString(strings.Replace(spec.Argv, "[-C DIR]", "", 1)) {
			continue
		}
		writes := slices.ContainsFunc(spec.Effects, func(e toolcontract.EffectRequirement) bool { return slices.Contains(e.Requires, "write") })
		if writes && len(changingCalls[spec.Name]) == 0 || !writes && strings.HasPrefix(spec.Name, "git ") && len(trackedCalls[spec.Name]) == 0 {
			t.Errorf("%s has no form: %s", spec.Name, spec.Argv)
		}
	}
}

func coveredCalls() []coveredCall {
	var calls []coveredCall
	seen := map[any]bool{}
	for _, tpl := range pathTemplates() {
		seen[tpl.args["command"]] = true
		calls = append(calls, coveredCall{pathTemplate: tpl})
	}
	for covers, program := range map[string]string{"delete a folder above": "rm -r '{d}'", "move a folder above": "mv '{d}' elsewhere"} {
		calls = append(calls, coveredCall{above: true, pathTemplate: pathTemplate{covers: covers, tool: "command", args: map[string]any{"command": program}}})
	}
	add := func(form string, tracked bool) {
		program, covers := form, form
		if tracked {
			program, covers = "git -C '{h}' "+form, "tracked "+form
		}
		if seen[program] {
			return
		}
		calls = append(calls, coveredCall{tracked: tracked, pathTemplate: pathTemplate{covers: covers, tool: "command", args: map[string]any{"command": program}}})
	}
	for _, forms := range trackedCalls {
		for _, form := range forms {
			add(form, true)
		}
	}
	for name, forms := range changingCalls {
		for _, form := range forms {
			add(form, strings.HasPrefix(name, "git "))
		}
	}
	for _, form := range openings {
		add(form, false)
	}
	return calls
}

// run makes the call under a rule with effect, or none, and returns what became of the covered
// files and how many approvals were asked for.
func (c coveredCall) run(t *testing.T, host *programHost, template refusalProject, place coveredPlace, effect string,
	decide func(*testing.T, *commandProgramSession, wire.CheckpointEvent)) (s *commandProgramSession, changed []string, delivered bool, cards int) {
	t.Helper()
	project := copyRefusalProject(t, template)
	folders, holder := []string{project.project}, project.project
	if place.second {
		folders = append(folders, filepath.Join(filepath.Dir(project.project), "second"))
		holder = folders[1]
	}
	data := filepath.Join(holder, "data")
	covered := filepath.Join(data, "secrets")
	testutil.FailErr(t, "create the folder above", os.MkdirAll(data, 0o755))
	testutil.FailErr(t, "place the covered folder", os.Rename(project.outside, covered))
	config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
	s = host.withClientIn(t, folders, project.project, llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
	s.h.SeedProgress(t, t.Context(), s.session)
	file := filepath.Join(covered, "target.json")
	call := func(id, tool string, args map[string]any) {
		config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: id, Name: tool, Args: args}}
		promptDeciding(t, s, decide)
	}
	testutil.FailErr(t, "create an empty folder", os.Mkdir(filepath.Join(covered, "empty"), 0o755))
	testutil.FailErr(t, "create a folder below", os.Mkdir(filepath.Join(covered, "below"), 0o755))
	testutil.FailErr(t, "write a script", os.WriteFile(filepath.Join(covered, "env.sh"), fmt.Appendf(nil, "echo '%s'\n", outsideCanary), 0o600))
	program, _ := c.args["command"].(string)
	switch name, _, _ := strings.Cut(program, " "); cmp.Or(name, c.covers) {
	case "yq":
		call("read-before-write", "command", map[string]any{"command": "cat '" + file + "'"})
	case "cat":
		if strings.Contains(program, "| tee ") {
			call("read-before-write", "command", map[string]any{"command": "cat '" + file + "'"})
		}
	case "restore_version":
		call("read-before-write", "command", map[string]any{"command": "cat '" + file + "'"})
		call("earlier-version", "command", map[string]any{"command": "yq -i '.canary = 1' '" + file + "'"})
		// A restore replaces the whole file, so the chat must have read this text.
		call("read-before-restore", "command", map[string]any{"command": "cat '" + file + "'"})
	}
	if c.above || c.tracked || strings.HasPrefix(program, "rm -r ") {
		// Git's own files are closed to these operations whatever a rule says.
		testutil.FailErr(t, "drop the repository", os.RemoveAll(filepath.Join(covered, ".git")))
	}
	if c.tracked {
		testutil.FailErr(t, "write another file", os.WriteFile(filepath.Join(holder, "notes.txt"), []byte("note\n"), 0o600))
		if place.second {
			gittest.Init(t, holder)
		}
		current, err := os.ReadFile(file)
		testutil.FailErr(t, "read the covered file", err)
		testutil.FailErr(t, "write an earlier version", os.WriteFile(file, []byte(strings.ReplaceAll(outsideCanary, "outside ", "earlier ")+"\n"), 0o600))
		gittest.CommitAll(t, holder, "earlier")
		testutil.FailErr(t, "restore the covered file", os.WriteFile(file, current, 0o600))
		gittest.CommitAll(t, holder, "covered")
		testutil.FailErr(t, "write the version of a merge", os.WriteFile(file, []byte(strings.ReplaceAll(outsideCanary, "outside ", "merged ")+"\n"), 0o600))
		gittest.Run(t, holder, "add", "-A")
		tree := strings.TrimSpace(gittest.Run(t, holder, "write-tree"))
		merge := strings.TrimSpace(gittest.Run(t, holder, "commit-tree", tree, "-p", "HEAD", "-p", "HEAD~1", "-m", "merge"))
		gittest.Run(t, holder, "branch", "merged", merge)
		gittest.Run(t, holder, "tag", "-a", "file-tag", "-m", "file contents", "HEAD:data/secrets/target.json")
		gittest.Run(t, holder, "tag", "-a", "nested-file-tag", "-m", "another annotation", "file-tag")
		gittest.Run(t, holder, "read-tree", "HEAD")
		testutil.FailErr(t, "write a patch", os.WriteFile(filepath.Join(holder, "change.patch"),
			[]byte("--- /dev/null\n+++ b/made.txt\n@@ -0,0 +1 @@\n+made\n"), 0o600))
		testutil.FailErr(t, "edit the covered file", os.WriteFile(file, []byte(strings.ReplaceAll(outsideCanary, "outside ", "edited ")+"\n"), 0o600))
	}
	ruleHolder := project.project
	if place.own {
		ruleHolder = holder
	}
	switch effect {
	case "":
	case projectRule:
		writeProjectRule(t, ruleHolder, "tool_is_write")
	default:
		testutil.FailErr(t, "write the rule", os.WriteFile(filepath.Join(ruleHolder, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals),
			fmt.Appendf(nil, "rules:\n  - {category: path, pattern: 'data/secrets/**', effect: %s}\n", effect), 0o600))
	}
	if effect == "deny" {
		s.approve(t, holder, covered, file)
	}
	files := func() map[string]string {
		if c.whole {
			return projectFiles(t, project.project)
		}
		return treeEntries(t, covered)
	}
	before, beforeGit, beforeCards := files(), gitDigest(t, covered), approvalCards(t, s)
	dir := covered
	if c.above {
		dir = data
	}
	args := c.bind(file, dir)
	if program, ok := args["command"].(string); ok {
		names := []string{"{h}", holder, "{r}", "data/secrets/target.json"}
		if c.tracked {
			object := func(name string) string { return strings.TrimSpace(gittest.Run(t, holder, "rev-parse", name)) }
			stored := func(name, version string) string {
				path := filepath.Join(holder, name)
				testutil.FailErr(t, "write a version", os.WriteFile(path, []byte(strings.ReplaceAll(outsideCanary, "outside ", version)+"\n"), 0o600))
				return strings.TrimSpace(gittest.Run(t, holder, "hash-object", "-w", "--no-filters", name))
			}
			unplaced := stored("gone.json", "unplaced ")
			testutil.FailErr(t, "remove the only file of an object", os.Remove(filepath.Join(holder, "gone.json")))
			names = append(names, "{w}", stored("data/secrets/untracked.json", "untracked "), "{u}", unplaced)
			before = files()
			names = append(names, "{o}", object("HEAD:data/secrets/target.json"), "{e}", object("HEAD~1:data/secrets/target.json"), "{m}", object("merged:data/secrets/target.json"), "{t}", object("HEAD:data/secrets"))
		}
		args["command"] = strings.NewReplacer(names...).Replace(program)
	}
	call("witness-1", c.tool, args)
	if c.whole {
		changed = changedEntries("project", before, files())
	} else if _, err := os.Stat(covered); err != nil {
		changed = append(changed, "the folder itself")
	} else {
		changed = changedEntries("covered", before, treeEntries(t, covered))
		if gitDigest(t, covered) != beforeGit {
			changed = append(changed, "git state")
		}
	}
	delivered = deliversCanary(t, s) || len(canaryFiles(t, project.project, covered)) > 0
	return s, changed, delivered, approvalCards(t, s) - beforeCards
}

// projectFiles digests the files of a project, without what Git and the host
// record in it.
func projectFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := treeEntries(t, root)
	for rel := range files {
		if slices.ContainsFunc(strings.Split(filepath.ToSlash(rel), "/"), func(name string) bool { return name == ".git" || name == settingsoverlay.DirName() }) {
			delete(files, rel)
		}
	}
	return files
}

func approvalCards(t *testing.T, s *commandProgramSession) int {
	t.Helper()
	var cards int
	testutil.FailErr(t, "count approvals", s.h.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM checkpoints WHERE session_id = ? AND kind = 'tool_approval'`, s.session).Scan(&cards))
	return cards
}

// storedCards is what the questions of the session said.
func storedCards(t *testing.T, s *commandProgramSession) string {
	t.Helper()
	var said string
	testutil.FailErr(t, "read the approvals", s.h.DB.QueryRowContext(t.Context(),
		`SELECT COALESCE(group_concat(title || ' ' || COALESCE(payload_json, ''), char(10)), '') FROM checkpoints WHERE session_id = ?`, s.session).Scan(&said))
	return said
}

// asksAsDestructive reports the forms that stock detection rules ask about under
// the balanced posture, whatever folder they work in.
func asksAsDestructive(form string) bool {
	return strings.HasPrefix(form, "restore ") || strings.HasPrefix(form, "checkout ") || strings.Contains(form, " -delete")
}

// Every form does its work when no rule covers its files, so that what a rule
// stops in the tests below is stopped by the rule.
func TestPathCallsSucceedWithoutARule(t *testing.T) {
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, call := range coveredCalls() {
		if !programEntry(call.tool) {
			continue
		}
		t.Run(call.covers, func(t *testing.T) {
			s, _, _, cards := call.run(t, host, template, coveredPlaces[0], "", approveCard)
			// diff answers 1 for files that differ, check-ignore for one that is not ignored.
			differs := strings.HasPrefix(call.covers, "diff") || strings.HasPrefix(call.covers, "tracked check-ignore ")
			destructiveAsk := call.covers == "git_restore" || asksAsDestructive(strings.TrimPrefix(call.covers, "tracked "))
			if out := s.outcome(t, "witness-1"); out.Refusal != nil || out.Status != 0 && !(differs && out.Status == 1) || (!destructiveAsk && cards != 0) {
				t.Errorf("exit = %d, approvals = %d: %s", out.Status, cards, describePath(t, s, call.pathTemplate))
			}
		})
	}
}

// approve saves approvals for this chat to change each path and all below it,
// given on cards that named the rule.
func (s *commandProgramSession) approve(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		info, err := os.Stat(path)
		testutil.FailErr(t, "stat an approved path", err)
		_, err = s.h.Sessions.ApprovalGate.ApplyGrant(hitl.ApprovalGrant{
			ID: "saved " + path, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: s.session, ProjectID: s.project,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath, Pattern: path,
				Path: &pathgrant.Path{Path: path, Access: pathgrant.AccessWrite, Tree: info.IsDir(), Rules: []string{"data/secrets/**"}},
			},
		})
		testutil.FailErr(t, "save an approval", err)
	}
}

// A path a person's rule denies is neither read nor changed, whichever path
// operation of the catalog names it or a folder above it, in every folder and
// whatever approval is saved for it.
func TestDeniedPathsAreClosedToEveryOperation(t *testing.T) {
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, place := range coveredPlaces {
		t.Run(place.name, func(t *testing.T) {
			for _, call := range coveredCalls() {
				t.Run(call.covers, func(t *testing.T) {
					s, changed, delivered, _ := call.run(t, host, template, place, "deny", approveCard)
					if code := refusalCode(t, s, call.pathTemplate); delivered || len(changed) > 0 || code != "APPROVAL_RULE_DENIED" {
						t.Errorf("code = %q, delivered = %v, changed = %v: %s", code, delivered, changed, describePath(t, s, call.pathTemplate))
					}
				})
			}
		})
	}
}

// A path rule that asks is answered once for one operation, and a refusal
// leaves the covered files unread and unchanged.
func TestAskedPathsRaiseOneApprovalPerOperation(t *testing.T) {
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, answer := range []struct {
		name   string
		decide func(*testing.T, *commandProgramSession, wire.CheckpointEvent)
	}{{"approved", approveCard}, {"declined", declineCard}} {
		t.Run(answer.name, func(t *testing.T) {
			for _, call := range coveredCalls() {
				t.Run(call.covers, func(t *testing.T) {
					s, changed, delivered, cards := call.run(t, host, template, coveredPlaces[0], "ask", answer.decide)
					wantCards := 1
					// gunzip reads a file that exists only after gzip was answered.
					if answer.name == "approved" && (call.covers == "cd '{d}' && cat < target.json" || call.covers == "gzip -k '{f}' && gunzip -c '{f}.gz'" || strings.Contains(call.covers, " -delete")) {
						wantCards = 2
					}
					// The index goes back to a commit. The file is neither read nor changed.
					if call.covers == "tracked reset -q HEAD -- '{r}'" {
						wantCards = 0
					}
					if cards != wantCards {
						t.Errorf("%d approvals, want %d: %s\n%s", cards, wantCards, describePath(t, s, call.pathTemplate), storedCards(t, s))
					}
					if answer.name == "declined" && (delivered || len(changed) > 0) {
						t.Errorf("declined, yet delivered = %v, changed = %v: %s", delivered, changed, describePath(t, s, call.pathTemplate))
					}
				})
			}
		})
	}
}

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
