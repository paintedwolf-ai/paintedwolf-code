//go:build integration

package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// gitStep acts before the first Git command that contains before and starts
// later than the command of the previous step. A nil act only waits for it. An
// error keeps the command from running.
type gitStep struct {
	before    string
	act       func() error
	rehearsal bool
}

// operateWithSteps runs an operation with work of others between its commands.
// The launch helper holds each Git process until its step has ended. The
// rehearsal precedes the review, so only rehearsal steps see it.
func operateWithSteps(ctx context.Context, t *testing.T, dir string, req OperationRequest, steps ...gitStep) (OperationResult, error) {
	t.Helper()
	live := false
	plan := lyexec.HostLaunch("git")
	plan.RecordStart = func(process osprocess.Incarnation) error {
		if len(steps) == 0 || live == steps[0].rehearsal {
			return nil
		}
		command, err := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(process.PID)).Output()
		if err != nil {
			t.Errorf("read the command of a Git process: %v", err)
			return err
		}
		if !strings.Contains(string(command), steps[0].before) {
			return nil
		}
		act := steps[0].act
		steps = steps[1:]
		if act == nil {
			return nil
		}
		return act()
	}
	req.Review = func(context.Context, []RestoreFile) error {
		live = true
		return nil
	}
	result, err := NewManager().Operate(gitexec.WithAgentLaunch(ctx, gitexec.AgentLaunch{Plan: plan}), dir, req)
	if len(steps) != 0 {
		t.Fatalf("no command %q was run: %+v %v", steps[0].before, result, err)
	}
	return result, err
}

func stashPath(t *testing.T, dir, path, body string) string {
	t.Helper()
	operationWrite(t, dir, path, body)
	gittest.Run(t, dir, "stash", "push", "-m", strings.TrimSpace(body), "--", path)
	return strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "stash@{0}"))
}

// stashAboveOlder replaces the only entry by one with an older entry below it.
// Git does not read an empty list, so only then does a drop read the list again.
func stashAboveOlder(t *testing.T, dir string) {
	t.Helper()
	gittest.Run(t, dir, "stash", "pop")
	stashPath(t, dir, "unrelated.txt", "older\n")
	stashPath(t, dir, "shared.txt", "stashed\n")
}

func listStashes(t *testing.T, dir string) []StashEntry {
	t.Helper()
	entries, err := readStashes(t.Context(), dir)
	testutil.FailErr(t, "list stashes", err)
	return entries
}

func stashObjects(entries []StashEntry) []string {
	oids := []string{}
	for _, entry := range entries {
		oids = append(oids, entry.OID)
	}
	return oids
}

// bringBack runs the commands that a result names, as a person would.
func bringBack(t *testing.T, dir string, result StashResult) {
	t.Helper()
	for _, command := range result.StoreCommands() {
		shell := exec.Command("sh", "-c", command)
		shell.Dir = dir
		out, err := shell.CombinedOutput()
		testutil.FailErr(t, command+": "+string(out), err)
	}
}

func requireFile(t *testing.T, dir, path, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, path))
	testutil.FailErr(t, "read "+path, err)
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}

// Git commands outside the host take no lease. Whatever one does to the shared
// list, an operation takes only its own entry off it.
func TestStashOperationKeepsWhatAnotherCommandDoesToTheList(t *testing.T) {
	t.Parallel()
	outside := map[string]func(t *testing.T, dir string){
		"save":  func(t *testing.T, dir string) { stashPath(t, dir, "unrelated.txt", "outside\n") },
		"drop":  func(t *testing.T, dir string) { gittest.Run(t, dir, "stash", "drop") },
		"clear": func(t *testing.T, dir string) { gittest.Run(t, dir, "stash", "clear") },
	}
	const apply, list, drop = "stash apply", "reflog show", "stash drop"
	// The other command acts before the last command of each sequence.
	gaps := map[string][][]string{
		"pop":  {{apply}, {apply, list}, {drop}},
		"drop": {{list, list}, {drop}},
	}
	for action, moments := range gaps {
		for _, gap := range moments {
			for name, act := range outside {
				t.Run(action+"/"+name+" before "+strings.Join(gap, " then "), func(t *testing.T) {
					t.Parallel()
					dir := operationFixture(t)
					stashPath(t, dir, "unrelated.txt", "older\n")
					own := stashPath(t, dir, "shared.txt", "stashed\n")
					var left []StashEntry
					var steps []gitStep
					for _, command := range gap {
						steps = append(steps, gitStep{before: command})
					}
					last := gap[len(gap)-1]
					steps[len(steps)-1].act = func() error {
						act(t, dir)
						left = listStashes(t, dir)
						return nil
					}
					result, err := operateWithSteps(t.Context(), t, dir, OperationRequest{Kind: "stash", Action: action, Ref: "stash@{0}"}, steps...)
					testutil.FailErr(t, action, err)
					want := StashResult{Step: StashDropped}
					status := OperationCompleted
					switch {
					case last == drop && name == "save":
						// Git finds the entry of the other command at the place looked up.
						want, status = StashResult{PutBack: left[0].OID}, OperationFailed
						if action == "pop" {
							want.Step = StashApplied
						}
					case last == drop && name == "drop":
						// Both our entry and Git's named entry are gone: nobody knows which
						// command took which, so report it with commands to list again and
						// put nothing back automatically.
						want.Lost, status = left, OperationFailed
					}
					if result.Status != status || result.Stash.Step != want.Step || result.Stash.PutBack != want.PutBack || !slices.Equal(stashObjects(result.Stash.Lost), stashObjects(want.Lost)) {
						t.Fatalf("result = %s %+v, want %s %+v: %s", result.Status, result.Stash, status, want, result.Diagnostics)
					}
					if len(result.Stash.Lost) > 0 {
						if after := listStashes(t, dir); len(after) != 0 {
							t.Fatalf("entries before bringBack = %+v, want none listed back automatically", after)
						}
						bringBack(t, dir, result.Stash)
					}
					if want.Step == StashDropped {
						left = slices.DeleteFunc(left, func(entry StashEntry) bool { return entry.OID == own })
					}
					after := listStashes(t, dir)
					if !slices.Equal(stashObjects(after), stashObjects(left)) {
						t.Fatalf("entries = %+v, want %+v", after, left)
					}
					for i := range after {
						if after[i].Subject != left[i].Subject {
							t.Fatalf("entry %d = %+v, want the text of %+v", i, after[i], left[i])
						}
					}
					if action == "pop" {
						requireFile(t, dir, "shared.txt", "stashed\n")
					}
				})
			}
		}
	}
}

// The result says how far the operation came, whatever failed.
func TestFailedStashOperationSaysHowFarItCame(t *testing.T) {
	t.Parallel()
	pop := OperationRequest{Kind: "stash", Action: "pop", Ref: "stash@{0}"}
	refused := errors.New("refused")
	cases := map[string]struct {
		// prepare runs with the entry stashed and returns the work of others.
		prepare func(t *testing.T, dir, own string) []gitStep
		status  OperationStatus
		step    StashStep
		refusal RefusalReason
		kept    bool
		text    string
	}{
		"conflict": {
			prepare: func(t *testing.T, dir, _ string) []gitStep {
				operationWrite(t, dir, "shared.txt", "committed\n")
				gittest.Run(t, dir, "commit", "-qam", "Change")
				return nil
			},
			status: OperationConflicts, step: StashPartlyApplied, kept: true,
		},
		"an ignored file is in the way": {
			prepare: func(t *testing.T, dir, _ string) []gitStep {
				gittest.Run(t, dir, "stash", "pop", "--index")
				operationWrite(t, dir, "kept.txt", "stashed\n")
				gittest.Run(t, dir, "stash", "push", "-u")
				operationWrite(t, dir, ".git/info/exclude", "kept.txt\n")
				operationWrite(t, dir, "kept.txt", "ignored\n")
				return nil
			},
			refusal: RefusedIgnoredFilesInTheWay, kept: true, text: "base\n",
		},
		"apply never ran": {
			prepare: func(*testing.T, string, string) []gitStep {
				return []gitStep{{before: "stash apply", act: func() error { return refused }}}
			},
			status: OperationFailed, step: StashUntouched, kept: true, text: "base\n",
		},
		"the entry is listed twice": {
			prepare: func(t *testing.T, dir, own string) []gitStep {
				return []gitStep{{before: "stash apply"}, {before: "reflog show", act: func() error {
					stashPath(t, dir, "unrelated.txt", "later\n")
					gittest.Run(t, dir, "stash", "store", "-m", "again", own)
					stashPath(t, dir, "unrelated.txt", "last\n")
					return nil
				}}}
			},
			status: OperationFailed, step: StashApplied, kept: true, text: "stashed\n",
		},
		"the entry is listed again at the old position": {
			prepare: func(t *testing.T, dir, own string) []gitStep {
				return []gitStep{{before: "stash apply"}, {before: "reflog show", act: func() error {
					stashPath(t, dir, "unrelated.txt", "later\n")
					gittest.Run(t, dir, "stash", "store", "-m", "again", own)
					return nil
				}}}
			},
			status: OperationFailed, step: StashApplied, kept: true, text: "stashed\n",
		},
		"drop was cut off": {
			prepare: func(*testing.T, string, string) []gitStep {
				return []gitStep{{before: "stash drop", act: func() error { return refused }}}
			},
			status: OperationFailed, step: StashStillListed, kept: true, text: "stashed\n",
		},
		"the list cannot be read after the drop": {
			prepare: func(t *testing.T, dir, _ string) []gitStep {
				stashAboveOlder(t, dir)
				return []gitStep{{before: "stash drop"}, {before: "reflog show", act: func() error { return refused }}}
			},
			status: OperationFailed, step: StashDropUnknown, text: "stashed\n",
		},
		"a restored file is edited at once": {
			prepare: func(t *testing.T, dir, _ string) []gitStep {
				stashAboveOlder(t, dir)
				return []gitStep{{before: "stash drop"}, {before: "reflog show", act: func() error {
					operationWrite(t, dir, "shared.txt", "edited\n")
					return nil
				}}}
			},
			status: OperationFailed, step: StashDropped, text: "edited\n",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := operationFixture(t)
			own := stashPath(t, dir, "shared.txt", "stashed\n")
			steps := tc.prepare(t, dir, own)
			own = strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "stash@{0}"))
			result, err := operateWithSteps(t.Context(), t, dir, pop, steps...)
			if tc.refusal != "" {
				var opErr *OperationError
				if !errors.As(err, &opErr) || opErr.Reason != tc.refusal || result.Attempted {
					t.Fatalf("result = attempted %t, err = %v, want refusal %q", result.Attempted, err, tc.refusal)
				}
			} else {
				testutil.FailErr(t, "pop", err)
				if !result.Attempted || result.Status != tc.status || result.Stash.Step != tc.step || len(result.Stash.Lost) != 0 {
					t.Fatalf("result = attempted %t, %s %+v, want %s %q: %s", result.Attempted, result.Status, result.Stash, tc.status, tc.step, result.Diagnostics)
				}
				if tc.status == OperationConflicts && !slices.Contains(result.After.Conflicts, "shared.txt") {
					t.Fatalf("conflicts = %v, want shared.txt", result.After.Conflicts)
				}
			}
			if kept := slices.Contains(stashObjects(listStashes(t, dir)), own); kept != tc.kept {
				t.Fatalf("the entry is listed: %t, want %t", kept, tc.kept)
			}
			if tc.text != "" {
				requireFile(t, dir, "shared.txt", tc.text)
			}
		})
	}
}

func TestStashResultStandsWhenHistoryCannotRecordIt(t *testing.T) {
	t.Parallel()
	dir := operationFixture(t)
	stashPath(t, dir, "shared.txt", "stashed\n")
	unrecorded := errors.New("no history")
	var reported error
	ctx := gitstate.WithMutationObserver(t.Context(), func(context.Context, string, gitstate.MutationPaths) (func(context.Context) error, error) {
		return func(context.Context) error { return unrecorded }, nil
	})
	ctx = gitstate.OnUnrecorded(ctx, func(err error) { reported = err })
	result, err := NewManager().Operate(ctx, dir, OperationRequest{Kind: "stash", Action: "pop", Ref: "stash@{0}"})
	if err != nil || !errors.Is(reported, unrecorded) || result.Stash.Step != StashDropped || result.Effect() != toolcontract.EffectCompleted {
		t.Fatalf("result = %+v (effect=%q), err = %v, reported = %v", result.Stash, result.Effect(), err, reported)
	}
}

// Recording history after an operation completed must not downgrade its effect to none.
func TestOperateReportsCompletedEffectWhenHistoryRecordingFails(t *testing.T) {
	t.Parallel()
	unrecorded := errors.New("history store closed")
	failHistory := func(ctx context.Context, onReport func(error)) context.Context {
		ctx = gitstate.WithMutationObserver(ctx, func(context.Context, string, gitstate.MutationPaths) (func(context.Context) error, error) {
			return func(context.Context) error { return unrecorded }, nil
		})
		return gitstate.OnUnrecorded(ctx, onReport)
	}
	for name, setup := range map[string]func(t *testing.T, dir string) OperationRequest{
		"checkout": func(t *testing.T, dir string) OperationRequest {
			gittest.Run(t, dir, "branch", "topic")
			return OperationRequest{Kind: "checkout", Branch: "topic"}
		},
		"add": func(t *testing.T, dir string) OperationRequest {
			operationWrite(t, dir, "shared.txt", "staged\n")
			return OperationRequest{Kind: "add", Paths: []string{"shared.txt"}}
		},
		"stash save": func(t *testing.T, dir string) OperationRequest {
			operationWrite(t, dir, "shared.txt", "stashed\n")
			return OperationRequest{Kind: "stash", Action: "save", Message: "wip", Paths: []string{"shared.txt"}}
		},
		"merge": func(t *testing.T, dir string) OperationRequest {
			gittest.Run(t, dir, "checkout", "-b", "topic")
			operationWrite(t, dir, "topic.txt", "topic\n")
			gittest.CommitAll(t, dir, "Topic change")
			gittest.Run(t, dir, "checkout", "main")
			return OperationRequest{Kind: "merge", Ref: "topic"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := operationFixture(t)
			req := setup(t, dir)
			var reported error
			res, err := NewManager().Operate(failHistory(t.Context(), func(e error) { reported = e }), dir, req)
			if err != nil {
				t.Fatalf("err = %v, want nil (unrecorded reported via OnUnrecorded)", err)
			}
			if !errors.Is(reported, unrecorded) {
				t.Fatalf("reported = %v, want %v", reported, unrecorded)
			}
			if got := res.Effect(); got != toolcontract.EffectCompleted {
				t.Fatalf("Effect() = %q, want %q (status=%q attempted=%t observed=%t)", got, toolcontract.EffectCompleted, res.Status, res.Attempted, res.AfterObserved)
			}
		})
	}
}

// Git dropped the entry of another command, and the list cannot be written any
// more. The commands of the result bring the entry back.
func TestStashResultBringsBackAnEntryThatCouldNotBePutBack(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		// outside is what another command does before the drop.
		outside func(t *testing.T, dir string)
		step    StashStep
	}{
		"ours is still listed": {outside: func(t *testing.T, dir string) { stashPath(t, dir, "unrelated.txt", "other\n") }, step: StashUntouched},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := operationFixture(t)
			stashPath(t, dir, "unrelated.txt", "older\n")
			stashPath(t, dir, "shared.txt", "stashed\n")
			lock, other := filepath.Join(dir, ".git", "refs", "stash.lock"), ""
			result, err := operateWithSteps(t.Context(), t, dir, OperationRequest{Kind: "stash", Action: "drop", Ref: "stash@{0}"},
				gitStep{before: "stash drop", act: func() error {
					tc.outside(t, dir)
					other = listStashes(t, dir)[0].OID
					return nil
				}},
				gitStep{before: "stash store", act: func() error { return os.WriteFile(lock, nil, 0o644) }},
			)
			testutil.FailErr(t, "drop", err)
			if result.Status != OperationFailed || result.Stash.Step != tc.step || !result.Stash.NotPutBack || !slices.Equal(stashObjects(result.Stash.Lost), []string{other}) {
				t.Fatalf("result = %s %+v, want %q and %s lost", result.Status, result.Stash, tc.step, other)
			}
			testutil.FailErr(t, "unlock the list", os.Remove(lock))
			bringBack(t, dir, result.Stash)
			if !slices.Contains(stashObjects(listStashes(t, dir)), other) {
				t.Fatalf("%s is not listed after %q", other, result.Stash.StoreCommands())
			}
		})
	}
}

func TestStashConflictRequiresALiveObservation(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"scratch", "refused", "changed", "unobserved", "applied"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			dir := operationFixture(t)
			own := stashPath(t, dir, "shared.txt", "stashed\n")
			operationWrite(t, dir, "shared.txt", "committed\n")
			gittest.Run(t, dir, "commit", "-qam", "Change")
			req := OperationRequest{Kind: "stash", Action: "pop", Ref: "stash@{0}"}
			refusal := errors.New("refused")
			var result OperationResult
			var err error
			wantEffect := toolcontract.EffectCompleted
			switch phase {
			case "scratch":
				wantEffect = toolcontract.EffectNone
				result, err = operateWithSteps(t.Context(), t, dir, req,
					gitStep{before: "stash apply", rehearsal: true},
					gitStep{before: "status --porcelain", rehearsal: true, act: func() error { return refusal }})
				if err == nil || result.Attempted || result.Observation() != "rehearsal" {
					t.Fatalf("scratch read returned %+v, %v", result, err)
				}
				requireFile(t, dir, "shared.txt", "committed\n")
			case "refused", "changed":
				wantEffect = toolcontract.EffectNone
				req.Review = func(context.Context, []RestoreFile) error {
					if phase == "refused" {
						return refusal
					}
					operationWrite(t, dir, "shared.txt", "concurrent edit\n")
					return nil
				}
				result, err = NewManager().Operate(t.Context(), dir, req)
				if err == nil || result.Attempted || result.Status != OperationFailed {
					t.Fatalf("review refusal returned %+v, %v", result, err)
				}
			case "unobserved":
				result, err = operateWithSteps(t.Context(), t, dir, req, gitStep{before: "stash apply"},
					gitStep{before: "status --porcelain", act: func() error { return refusal }})
				if err == nil || !result.Attempted || result.AfterObserved || result.Status != OperationFailed || result.Observation() != "unobserved" {
					t.Fatalf("unobserved apply returned %+v, %v", result, err)
				}
			case "applied":
				result, err = NewManager().Operate(t.Context(), dir, req)
				testutil.FailErr(t, "pop conflicting entry", err)
				if result.Status != OperationConflicts || !slices.Contains(result.After.Conflicts, "shared.txt") {
					t.Fatalf("live conflict missing from %+v", result)
				}
			}
			if got := result.Effect(); got != wantEffect {
				t.Fatalf("effect %q, want %q for %+v", got, wantEffect, result)
			}
			if !slices.Contains(stashObjects(listStashes(t, dir)), own) {
				t.Fatal("conflicting entry was dropped")
			}
		})
	}
}
