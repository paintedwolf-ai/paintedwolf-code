package forbiddencalls

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// The compiler demands a sourceview.Checked where a change is recorded. This rule
// keeps writes from being made beside that.
var checkedWrites = []invariants.Invariant{{
	Name:  "native-writes-hold-a-check",
	Claim: "A tool replaces or removes file content only with a sourceview.Checked, and only GitMutations runs the Git commands that do so, with a review of what they take away.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/tools/native", "prepareAgentMutation"),
		invariants.Func("internal/tools/native/sourceview", "CheckReplaced"),
		invariants.Func("internal/tools/native", "checkTakenFrom"),
	},
	Check: checkWritesAreChecked,
}}

func checkWritesAreChecked(r *invariants.Run) {
	const native = internalPath + "tools/native"
	identities := func(pkg, recv string, names ...string) []invariants.Identity {
		var ids []invariants.Identity
		for _, name := range names {
			ids = append(ids, invariants.Identity{Pkg: pkg, Recv: recv, Name: name})
		}
		return ids
	}
	for _, door := range []struct {
		dir, want string
		effects   []invariants.Identity
		evidence  []invariants.Identity
	}{{
		dir:  "internal/tools/native",
		want: "take a sourceview.Checked for this path, or record the change with prepareAgentMutation",
		effects: identities(internalPath+"fseffect", "", "Replace", "StageReplace", "CreateExclusive", "Link", "Remove", "RemoveTreeGuarded",
			"Rename", "RenameNoReplace", "RenameGuarded", "RelocateGuarded", "ReplaceByRelocateGuarded", "ReplaceChild", "RemoveChild", "RemoveRootEntry"),
		evidence: append(identities(native+"/sourceview", "", "Checked"), identities(native, "", "prepareAgentMutation")...),
	}, {
		dir:  "internal/tools",
		want: "review what the Git command takes away in a method of native.GitMutations",
		effects: append(identities(internalPath+"git", "GitManager", "Operate", "Restore", "Commit", "Stash", "DiscardAll", "Pull", "Checkout"),
			append(identities(native+"/gitcmd", "Backend", "RemoveWorktree"), identities(native, "WorktreeRemover", "RemoveWorktree")...)...),
		evidence: identities(native, "", "gitReview", "checkTakenFrom"),
	}} {
		checked := 0
		for _, f := range r.GoFiles(invariants.Production, door.dir) {
			holds := map[*ast.FuncDecl]bool{}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				holds[f.EnclosingFunc(ref.Pos)] = true
			}, door.evidence...)
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				checked++
				if fn := f.EnclosingFunc(ref.Pos); fn == nil || !holds[fn] {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "%s", door.want)
				}
			}, door.effects...)
		}
		r.Expect(checked, "checked changes below "+door.dir)
	}
}
