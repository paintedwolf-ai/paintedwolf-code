package settings

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/testutil"
)

type fixedRules []ApprovalRule

func (r fixedRules) RuleLayers(context.Context, string) ApprovalRuleLayers {
	return ApprovalRuleLayers{Device: r}
}

// A path rule is answered for the files a saved approval was given for, and by
// no approval of a tool or a command.
func TestSavedApprovalsAnswerAPathRuleForTheirOwnFiles(t *testing.T) {
	project := fspath.CanonicalPath(t.TempDir())
	held, second := filepath.Join(project, "held", "one.txt"), filepath.Join(project, "held", "two.txt")
	free := filepath.Join(project, "free.txt")
	link, other := filepath.Join(project, "held", "link"), filepath.Join(project, "held", "other")
	inside := filepath.Join(project, "held", "inside")
	testutil.FailErr(t, "make folder", os.Mkdir(filepath.Dir(held), 0o700))
	for name, target := range map[string]string{link: free, other: free, inside: held} {
		testutil.FailErr(t, "write file", os.WriteFile(target, []byte("x"), 0o600))
		testutil.FailErr(t, "write link", os.Symlink(target, name))
	}
	actionOf := func(tool string, files ...string) hitl.ProposedAction {
		var resolved []string
		for _, file := range files {
			resolved = append(resolved, fspath.CanonicalPath(file))
		}
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: tool, Args: map[string]any{"command": "cat listed"}, Files: files, EntryFiles: files, ResolvedFiles: resolved, OnlyReads: true},
			Scope:      hitl.ActionScope{ProjectID: "project", ProjectDir: project, SessionID: "chat", Folders: []pathrule.Folder{{ID: "primary", Project: project, Here: project, Primary: true}}},
			Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressDeny, Roots: []string{project}}},
		}
		for _, file := range files {
			action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets, hitl.NativePathTarget{Path: file})
		}
		return action
	}
	pathGrant := func(path string, tree bool) hitl.ApprovalGrant {
		return hitl.ApprovalGrant{
			ID: "path", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", ProjectID: "project",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: path, Path: &pathgrant.Path{Path: path, Access: pathgrant.AccessRead, Tree: tree, Rules: []string{"held/**"}}},
		}
	}
	beforeTheRule := pathGrant(held, false)
	beforeTheRule.Predicate.Path.Rules = nil
	linkGrant := func(name, target string) hitl.ApprovalGrant {
		grant := pathGrant(target, false)
		grant.ApprovedPath = name
		return grant
	}
	toolGrant := hitl.ApprovalGrant{
		ID: "tool", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", ProjectID: "project",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryTool, Pattern: "read"},
	}
	// The answer to the card of an earlier call.
	carded := func(earlier hitl.ProposedAction) func(*testing.T, *RuleApprovalGate) hitl.ApprovalGrant {
		return func(t *testing.T, g *RuleApprovalGate) hitl.ApprovalGrant {
			result, err := g.Evaluate(t.Context(), earlier)
			testutil.FailErr(t, "evaluate the earlier call", err)
			offers, err := g.GrantOffers(earlier, result)
			testutil.FailErr(t, "offers", err)
			for _, offer := range offers {
				if offer.Rung == hitl.ApprovalRungChat {
					return offer.Grant
				}
			}
			t.Fatalf("the card offers no approval for the chat: %+v", offers)
			return hitl.ApprovalGrant{}
		}
	}
	fixed := func(grant hitl.ApprovalGrant) func(*testing.T, *RuleApprovalGate) hitl.ApprovalGrant {
		return func(*testing.T, *RuleApprovalGate) hitl.ApprovalGrant { return grant }
	}
	for name, tc := range map[string]struct {
		grant  func(*testing.T, *RuleApprovalGate) hitl.ApprovalGrant
		action hitl.ProposedAction
		asks   bool
	}{
		"the tool":                              {fixed(toolGrant), actionOf("read", held), true},
		"the command before the rule":           {fixed(hitl.ExactActionOffer(actionOf("command", held)).Grant), actionOf("command", held), true},
		"the file":                              {fixed(pathGrant(held, false)), actionOf("command", held), false},
		"the file, before the rule":             {fixed(beforeTheRule), actionOf("command", held), true},
		"the folder":                            {fixed(pathGrant(filepath.Dir(held), true)), actionOf("command", held, second), false},
		"another file":                          {fixed(pathGrant(second, false)), actionOf("command", held), true},
		"one of two files":                      {fixed(pathGrant(held, false)), actionOf("command", held, second), true},
		"the command's own card":                {carded(actionOf("command", held)), actionOf("command", held), false},
		"the tool's own card":                   {carded(actionOf("read", held)), actionOf("read", held), false},
		"the tool's card, another file":         {carded(actionOf("read", held)), actionOf("read", second), true},
		"the command's card, a file more":       {carded(actionOf("command", held)), actionOf("command", held, second), true},
		"the command's card, an uncovered file": {carded(actionOf("command", held)), actionOf("command", held, free), false},
		"the file a link leads to":              {fixed(pathGrant(free, false)), actionOf("command", link), true},
		"the link":                              {fixed(linkGrant(link, free)), actionOf("command", link), false},
		"another link to the file":              {fixed(linkGrant(other, free)), actionOf("command", link), true},
		"a link that led elsewhere":             {fixed(linkGrant(link, second)), actionOf("command", link), true},
		"the folder of the link and its file":   {fixed(pathGrant(project, true)), actionOf("command", link), false},
		"the file's card, a link to it":         {carded(actionOf("command", held)), actionOf("command", inside), true},
		"the link's own card":                   {carded(actionOf("command", inside)), actionOf("command", inside), false},
	} {
		t.Run(name, func(t *testing.T) {
			g := ladderGate(t)
			g.sources.ApprovalRules = fixedRules{{Category: ApprovalCategoryPath, Pattern: "held/**", Effect: ApprovalEffectAsk}}
			if _, err := g.ApplyGrant(tc.grant(t, g)); err != nil {
				t.Fatal(err)
			}
			result, err := g.Evaluate(t.Context(), tc.action)
			testutil.FailErr(t, "evaluate", err)
			if result.Required() != tc.asks {
				t.Errorf("asks = %v, want %v: %+v", result.Required(), tc.asks, result.Decision)
			}
			held := false
			reads := g.ReadHolds(t.Context(), tc.action)
			for i, file := range tc.action.Invocation.Files {
				_, one := reads.Of(hitl.FoundFile{Path: tc.action.Invocation.ResolvedFiles[i], Named: file, Entry: file})
				held = held || one
			}
			if held != tc.asks {
				t.Errorf("a file it reads is held = %v, want %v", held, tc.asks)
			}
		})
	}
}

// A folder's own rule says nothing about files when the folder is not known.
func TestRuleOfAnUnknownFolderCoversNothing(t *testing.T) {
	second, first := t.TempDir(), t.TempDir()
	rule := ApprovalRule{Category: ApprovalCategoryPath, Pattern: "**", Effect: ApprovalEffectDeny, Source: ApprovalRuleSource{Folder: "second"}}
	known := []pathrule.Folder{{ID: "second", Project: second, Here: second}}
	if !pathrule.Bind(rule.pathRules(known)).Covers(filepath.Join(second, "a")) {
		t.Error("the rule does not hold in its folder")
	}
	for _, folders := range [][]pathrule.Folder{nil, {{ID: "first", Project: first, Here: first}}} {
		if pathrule.Bind(rule.pathRules(folders)).Covers(filepath.Join(first, "a")) {
			t.Errorf("with the folders %v the rule covers a file of another folder", folders)
		}
	}
}

// Two attached folders can have a rule of the same words. An approval for the
// rule of one is none for the other's.
func TestAnApprovalNamesTheFolderOfItsRule(t *testing.T) {
	first, second := fspath.CanonicalPath(t.TempDir()), fspath.CanonicalPath(t.TempDir())
	folders := []pathrule.Folder{{ID: "first", Project: first, Here: first, Primary: true}, {ID: "second", Project: second, Here: second}}
	rules := fixedRules{
		{Category: ApprovalCategoryPath, Pattern: "held/**", Effect: ApprovalEffectAsk, Source: ApprovalRuleSource{Folder: "first"}},
		{Category: ApprovalCategoryPath, Pattern: "held/**", Effect: ApprovalEffectAsk, Source: ApprovalRuleSource{Folder: "second"}},
	}
	for place, file := range map[string]string{"first": filepath.Join(first, "held", "key"), "second": filepath.Join(second, "held", "key")} {
		for _, named := range []string{"first", "second"} {
			t.Run(named+" approved, file in "+place, func(t *testing.T) {
				g := ladderGate(t)
				g.sources.ApprovalRules = rules
				_, err := g.ApplyGrant(hitl.ApprovalGrant{
					ID: "path", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", ProjectID: "project",
					Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: file,
						Path: &pathgrant.Path{Path: file, Access: pathgrant.AccessRead, Rules: []string{pathrule.Key(named, "held/**")}}},
				})
				testutil.FailErr(t, "approve", err)
				result, err := g.Evaluate(t.Context(), hitl.ProposedAction{
					Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "cat key"}, Files: []string{file}, EntryFiles: []string{file}, ResolvedFiles: []string{file},
						OnlyReads: true, NativePathTargets: []hitl.NativePathTarget{{Path: file}}},
					Scope:     hitl.ActionScope{ProjectID: "project", ProjectDir: first, SessionID: "chat", Folders: folders},
					Execution: hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressDeny, Roots: []string{first, second}}},
				})
				testutil.FailErr(t, "evaluate", err)
				if result.Required() != (named != place) {
					t.Errorf("asks = %v, want %v", result.Required(), named != place)
				}
			})
		}
	}
}

// A repository's stored object, named itself or through a link, can hold any
// file, so a read of one asks for whichever file a rule covers.
func TestAStoredObjectCanHoldAnyRuledFile(t *testing.T) {
	root := fspath.CanonicalPath(t.TempDir())
	object, link, plain := gitrepo.StoredObjectFile(root, strings.Repeat("a", 40)), filepath.Join(root, "link"), filepath.Join(root, "plain")
	testutil.FailErr(t, "make storage", os.MkdirAll(filepath.Dir(object), 0o700))
	for _, file := range []string{object, plain} {
		testutil.FailErr(t, "write file", os.WriteFile(file, []byte("x"), 0o600))
	}
	testutil.FailErr(t, "write link", os.Symlink(object, link))
	for file, asks := range map[string]bool{object: true, link: true, plain: false} {
		g := ladderGate(t)
		g.sources.ApprovalRules = fixedRules{{Category: ApprovalCategoryPath, Pattern: "held/**", Effect: ApprovalEffectAsk}}
		result, err := g.Evaluate(t.Context(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "cat it"}, Files: []string{file}, EntryFiles: []string{file},
				ResolvedFiles: []string{fspath.CanonicalPath(file)}, OnlyReads: true, NativePathTargets: []hitl.NativePathTarget{{Path: file}}},
			Scope:     hitl.ActionScope{ProjectID: "project", ProjectDir: root, SessionID: "chat", Folders: []pathrule.Folder{{ID: "primary", Project: root, Here: root, Primary: true}}},
			Execution: hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressDeny, Roots: []string{root}}},
		})
		testutil.FailErr(t, "evaluate", err)
		if result.Required() != asks {
			t.Errorf("a read of %s asks = %v, want %v", filepath.Base(file), result.Required(), asks)
		}
	}
}
