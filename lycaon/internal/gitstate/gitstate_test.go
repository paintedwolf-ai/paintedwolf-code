package gitstate

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func repoAt(commit, ref string) State {
	return State{Repo: RepoPresent, HeadCommit: commit, HeadRef: ref}
}

func TestClassifyUnmovedPositionIsSilent(t *testing.T) {
	if got := Classify(repoAt("aaa", "main"), repoAt("aaa", "main"), time.Time{}, nil); len(got) != 0 {
		t.Fatalf("transitions = %+v", got)
	}
}

func TestClassifyRepoLifecycle(t *testing.T) {
	appeared := Classify(State{Repo: RepoAbsent}, repoAt("aaa", "main"), time.Time{}, nil)
	if len(appeared) != 1 || appeared[0].Kind != api.SourceGitChangeRepoAppeared ||
		appeared[0].ToCommit != "aaa" || appeared[0].ToRef != "main" {
		t.Fatalf("appeared = %+v", appeared)
	}
	gone := Classify(repoAt("aaa", "main"), State{Repo: RepoAbsent}, time.Time{}, nil)
	if len(gone) != 1 || gone[0].Kind != api.SourceGitChangeRepoGone || gone[0].FromCommit != "aaa" {
		t.Fatalf("gone = %+v", gone)
	}
}

// A repository that cannot be read is not gone, and what moved meanwhile is told
// once it can be read again.
func TestClassifyAroundAPositionThatCannotBeRead(t *testing.T) {
	unread := State{Repo: RepoUnreadable, HeadCommit: "aaa", HeadRef: "main"}
	log := []RefLogEntry{{Commit: "bbb", Subject: "commit: go on"}, {Commit: "aaa", Subject: "commit: earlier"}}
	for name, tc := range map[string]struct {
		prev, next State
		want       []api.SourceGitChangeKind
	}{
		"no longer readable":      {repoAt("aaa", "main"), unread, nil},
		"readable and unmoved":    {unread, repoAt("aaa", "main"), nil},
		"readable and moved":      {unread, repoAt("bbb", "main"), []api.SourceGitChangeKind{api.SourceGitChangeCommit}},
		"removed":                 {unread, State{Repo: RepoAbsent}, []api.SourceGitChangeKind{api.SourceGitChangeRepoGone}},
		"never read, then read":   {State{Repo: RepoUnreadable}, repoAt("aaa", "main"), nil},
		"never read, and removed": {State{Repo: RepoUnreadable}, State{Repo: RepoAbsent}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var kinds []api.SourceGitChangeKind
			got := Classify(tc.prev, tc.next, time.Time{}, log)
			for _, transition := range got {
				kinds = append(kinds, transition.Kind)
			}
			if !slices.Equal(kinds, tc.want) {
				t.Fatalf("transitions = %+v, want %v", got, tc.want)
			}
		})
	}
}

func TestClassifySingleReflogActions(t *testing.T) {
	cases := []struct {
		subject string
		kind    api.SourceGitChangeKind
		detail  string
	}{
		{"commit: Fix the bug", api.SourceGitChangeCommit, "Fix the bug"},
		{"commit (initial): First", api.SourceGitChangeCommit, "First"},
		{"commit (amend): Fix harder", api.SourceGitChangeAmend, "Fix harder"},
		{"checkout: moving from main to feature-x", api.SourceGitChangeCheckout, "moving from main to feature-x"},
		{"merge feature-x: Fast-forward", api.SourceGitChangeMerge, "Fast-forward"},
		{"rebase (finish): returning to refs/heads/main", api.SourceGitChangeRebase, "returning to refs/heads/main"},
		{"rebase -i (pick): Fix the bug", api.SourceGitChangeRebase, "Fix the bug"},
		{"pull: Fast-forward", api.SourceGitChangePull, "Fast-forward"},
		{"reset: moving to HEAD~1", api.SourceGitChangeReset, "moving to HEAD~1"},
		{"cherry-pick: Fix elsewhere", api.SourceGitChangeCherryPick, "Fix elsewhere"},
		{"revert: Revert \"Fix\"", api.SourceGitChangeRevert, "Revert \"Fix\""},
		{"clone: from https://example.com/repo.git", api.SourceGitChangeClone, "from https://example.com/repo.git"},
	}
	for _, tc := range cases {
		got := Classify(repoAt("aaa", "main"), repoAt("bbb", "main"), time.Time{}, []RefLogEntry{
			{Commit: "bbb", Subject: tc.subject},
			{Commit: "aaa", Subject: "commit: earlier"},
		})
		if len(got) != 1 {
			t.Fatalf("%q: transitions = %+v", tc.subject, got)
		}
		if got[0].Kind != tc.kind || got[0].Detail != tc.detail {
			t.Fatalf("%q: kind=%s detail=%q", tc.subject, got[0].Kind, got[0].Detail)
		}
		if got[0].FromCommit != "aaa" || got[0].ToCommit != "bbb" ||
			got[0].FromRef != "main" || got[0].ToRef != "main" {
			t.Fatalf("%q: endpoints = %+v", tc.subject, got[0])
		}
	}
}

func TestClassifyExpandsAMultiEntryRun(t *testing.T) {
	got := Classify(repoAt("aaa", "main"), repoAt("ccc", "work"), time.Time{}, []RefLogEntry{
		{Commit: "ccc", Subject: "commit: Second"},
		{Commit: "bbb", Subject: "checkout: moving from main to work"},
		{Commit: "aaa", Subject: "commit: earlier"},
	})
	if len(got) != 2 {
		t.Fatalf("transitions = %+v", got)
	}
	// Oldest first: the checkout, then the commit.
	if got[0].Kind != api.SourceGitChangeCheckout || got[0].FromCommit != "aaa" ||
		got[0].ToCommit != "bbb" || got[0].FromRef != "main" || got[0].ToRef != "" {
		t.Fatalf("first = %+v", got[0])
	}
	if got[1].Kind != api.SourceGitChangeCommit || got[1].FromCommit != "bbb" ||
		got[1].ToCommit != "ccc" || got[1].ToRef != "work" {
		t.Fatalf("second = %+v", got[1])
	}
}

func TestClassifyUnexplainedMovementIsUnknown(t *testing.T) {
	// prev's commit never appears: the reflog expired or belongs to a fresh clone.
	got := Classify(repoAt("aaa", "main"), repoAt("bbb", "main"), time.Time{}, []RefLogEntry{
		{Commit: "bbb", Subject: "commit: unrelated"},
		{Commit: "zzz", Subject: "commit: unrelated"},
	})
	if len(got) != 1 || got[0].Kind != api.SourceGitChangeUnknown {
		t.Fatalf("transitions = %+v", got)
	}
	if got[0].FromCommit != "aaa" || got[0].ToCommit != "bbb" {
		t.Fatalf("endpoints = %+v", got[0])
	}
}

func TestClassifyRefOnlyChange(t *testing.T) {
	confirmed := Classify(repoAt("aaa", "main"), repoAt("aaa", "work"), time.Time{}, []RefLogEntry{
		{Commit: "aaa", Subject: "checkout: moving from main to work"},
	})
	if len(confirmed) != 1 || confirmed[0].Kind != api.SourceGitChangeCheckout {
		t.Fatalf("confirmed = %+v", confirmed)
	}
	const wide = "end\u3000"
	confirmed = Classify(repoAt("aaa", "main"), repoAt("aaa", wide), time.Time{}, []RefLogEntry{
		{Commit: "aaa", Subject: "checkout: moving from main to " + wide},
	})
	if len(confirmed) != 1 || confirmed[0].Kind != api.SourceGitChangeCheckout {
		t.Fatalf("a branch that ends in a wide space = %+v", confirmed)
	}
	// A rename (branch -m) writes no HEAD reflog entry; the movement is stated
	// as unexplained, never guessed to be a checkout.
	unexplained := Classify(repoAt("aaa", "main"), repoAt("aaa", "renamed"), time.Time{}, []RefLogEntry{
		{Commit: "aaa", Subject: "commit: earlier"},
	})
	if len(unexplained) != 1 || unexplained[0].Kind != api.SourceGitChangeUnknown {
		t.Fatalf("unexplained = %+v", unexplained)
	}
}

func TestClassifyCollapsesAnOverlongRun(t *testing.T) {
	reflog := make([]RefLogEntry, 0, MaxTransitionsPerObservation+3)
	for i := MaxTransitionsPerObservation + 1; i >= 1; i-- {
		reflog = append(reflog, RefLogEntry{
			Commit: fmt.Sprintf("c%02d", i), Subject: "commit: step",
		})
	}
	reflog = append(reflog, RefLogEntry{Commit: "aaa", Subject: "commit: base"})
	got := Classify(repoAt("aaa", "main"), repoAt(reflog[0].Commit, "main"), time.Time{}, reflog)
	if len(got) != 1 || got[0].Kind != api.SourceGitChangeOther {
		t.Fatalf("transitions = %+v", got)
	}
	if got[0].FromCommit != "aaa" || got[0].ToCommit != reflog[0].Commit || got[0].Detail == "" {
		t.Fatalf("collapsed = %+v", got[0])
	}
}

func TestClassifyUnrecognizedActionIsOtherWithDetail(t *testing.T) {
	got := Classify(repoAt("aaa", "main"), repoAt("bbb", "main"), time.Time{}, []RefLogEntry{
		{Commit: "bbb", Subject: "filter-branch: rewritten"},
		{Commit: "aaa", Subject: "commit: earlier"},
	})
	if len(got) != 1 || got[0].Kind != api.SourceGitChangeOther {
		t.Fatalf("transitions = %+v", got)
	}
	if got[0].Detail != "filter-branch: rewritten" {
		t.Fatalf("detail = %q", got[0].Detail)
	}
}

// What happened before a position was observed is never new, and what happened
// since is never lost.
func TestClassifyAfterAPositionWithoutACommit(t *testing.T) {
	observed := time.Unix(1000, 500)
	older := RefLogEntry{Commit: "aaa", When: time.Unix(900, 0), Subject: "commit (initial): begin"}
	first := RefLogEntry{Commit: "bbb", When: time.Unix(1000, 0), Subject: "commit (initial): begin here"}
	second := RefLogEntry{Commit: "ccc", When: time.Unix(1100, 0), Subject: "commit: go on"}
	entry := func(subject string) RefLogEntry {
		return RefLogEntry{Commit: "ddd", When: time.Unix(1100, 0), Subject: subject}
	}
	commit, unknown := api.SourceGitChangeCommit, api.SourceGitChangeUnknown
	for name, tc := range map[string]struct {
		ref    string
		reflog []RefLogEntry
		want   []api.SourceGitChangeKind
	}{
		"first commits of the repository": {"main", []RefLogEntry{second, first}, []api.SourceGitChangeKind{commit, commit}},
		"a new branch beside others":      {"new", []RefLogEntry{second, first, older}, []api.SourceGitChangeKind{commit, commit}},
		"a commit dated before":           {"main", []RefLogEntry{older}, []api.SourceGitChangeKind{unknown}},
		"no log":                          {"main", nil, []api.SourceGitChangeKind{unknown}},
		"commits that were not seen":      {"main", []RefLogEntry{second, older}, []api.SourceGitChangeKind{unknown}},
		"back to another branch":          {"new", []RefLogEntry{entry("checkout: moving from new to main"), older}, []api.SourceGitChangeKind{unknown}},
		"first commit by a pull":          {"new", []RefLogEntry{entry("pull: Fast-forward"), older}, []api.SourceGitChangeKind{unknown}},
		"first commit by a reset":         {"new", []RefLogEntry{entry("reset: moving to main"), older}, []api.SourceGitChangeKind{unknown}},
		"never read":                      {unreadBranch, []RefLogEntry{second, older}, nil},
		"never read, nothing since":       {unreadBranch, []RefLogEntry{older}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			next := repoAt("ccc", "main")
			if len(tc.reflog) > 0 {
				next.HeadCommit = tc.reflog[0].Commit
			}
			var kinds []api.SourceGitChangeKind
			got := Classify(repoAt("", tc.ref), next, observed, tc.reflog)
			for _, transition := range got {
				kinds = append(kinds, transition.Kind)
			}
			if !slices.Equal(kinds, tc.want) {
				t.Fatalf("transitions = %+v, want %v", got, tc.want)
			}
			if len(got) > 0 && (got[0].FromCommit != "" || got[len(got)-1].ToCommit != next.HeadCommit) {
				t.Fatalf("endpoints = %+v", got)
			}
		})
	}
}

func TestClassifyIgnoresReflogEntriesNewerThanNext(t *testing.T) {
	reflog := []RefLogEntry{
		{Commit: "ccc", Subject: "commit: Third"},
		{Commit: "bbb", Subject: "commit: Second"},
		{Commit: "aaa", Subject: "commit: First"},
	}

	first := Classify(repoAt("aaa", "main"), repoAt("bbb", "main"), time.Time{}, reflog)
	if len(first) != 1 || first[0].Kind != api.SourceGitChangeCommit ||
		first[0].FromCommit != "aaa" || first[0].ToCommit != "bbb" || first[0].Detail != "Second" {
		t.Fatalf("first observation with reflog ahead = %+v, want only aaa->bbb", first)
	}

	second := Classify(repoAt("bbb", "main"), repoAt("ccc", "main"), time.Time{}, reflog)
	if len(second) != 1 || second[0].Kind != api.SourceGitChangeCommit ||
		second[0].FromCommit != "bbb" || second[0].ToCommit != "ccc" || second[0].Detail != "Third" {
		t.Fatalf("second observation = %+v, want only bbb->ccc", second)
	}

	chain := append(append([]Transition(nil), first...), second...)
	if len(chain) != 2 || chain[0].ToCommit != "bbb" || chain[1].FromCommit != "bbb" || chain[1].ToCommit != "ccc" {
		t.Fatalf("full chain = %+v, want [aaa->bbb, bbb->ccc]", chain)
	}

	// If next's commit is not in the reflog at all, record one unknown move.
	missingNext := Classify(repoAt("aaa", "main"), repoAt("bbb", "main"), time.Time{}, []RefLogEntry{
		{Commit: "ccc", Subject: "commit: Third"},
		{Commit: "aaa", Subject: "commit: First"},
	})
	if len(missingNext) != 1 || missingNext[0].Kind != api.SourceGitChangeUnknown ||
		missingNext[0].FromCommit != "aaa" || missingNext[0].ToCommit != "bbb" {
		t.Fatalf("missing next commit = %+v, want one unknown aaa->bbb transition", missingNext)
	}

	// Ref-only change with a newer commit ahead in the reflog still reads next's row.
	refOnly := Classify(repoAt("aaa", "main"), repoAt("aaa", "work"), time.Time{}, []RefLogEntry{
		{Commit: "bbb", Subject: "commit: newer"},
		{Commit: "aaa", Subject: "checkout: moving from main to work"},
	})
	if len(refOnly) != 1 || refOnly[0].Kind != api.SourceGitChangeCheckout ||
		refOnly[0].FromRef != "main" || refOnly[0].ToRef != "work" {
		t.Fatalf("ref-only change with reflog ahead = %+v, want checkout main->work", refOnly)
	}
}
