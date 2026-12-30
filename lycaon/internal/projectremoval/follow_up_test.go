package projectremoval

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func owedByFolder() FollowUp {
	return FollowUp{
		Paths: []string{"/notes"}, Label: "notes", WorkEnded: true,
		Folders: []Folder{{ID: "one", Label: "notes", Variable: "notes", Path: "/notes", Primary: true}, {ID: "two", Label: "web", Variable: "web", Path: "/web"}},
		Chats: []ChatNotice{
			{ChatID: "had work", Workers: []EndedWorker{{Name: "Ada", AgentType: "implementer"}}, Changes: []EndedChange{{Worker: "Ada", MergedFiles: []string{"a.txt"}}}},
			{ChatID: "had none"},
		},
	}
}

// What a record holds in any state comes back from the database as it was.
func TestARecordSurvivesTheDatabase(t *testing.T) {
	due, cleaned, paid := owedByFolder(), owedByFolder(), owedByFolder()
	due.Due = true
	cleaned.Due, cleaned.Cleaned = true, true
	paid.Due, paid.Chats, paid.Paths = true, []ChatNotice{}, nil
	planned := owedByFolder()
	for name, row := range map[string]record{
		"accepted":             {},
		"planned":              {FollowUp: &planned},
		"due":                  {FollowUp: &due},
		"chats still to tell":  {FollowUp: &cleaned},
		"cleanup still to do":  {FollowUp: &paid},
		"settled":              {Settled: true},
		"nothing in it is set": {FollowUp: &FollowUp{}},
	} {
		t.Run(name, func(t *testing.T) {
			store := NewStore(testdbfixture.Open(t, "removals.db"))
			row.ProjectID, row.Request = "project", "{}"
			row.Result = wire.ProjectRemovalResult{OperationID: uuid.NewString(), ProjectID: "project", RootID: "one", RootState: "removed", ProjectState: "retained", Extensions: []string{}, MergedFiles: []string{"a.txt"}}
			testutil.FailErr(t, "begin", store.begin(t.Context(), row))
			begun, _, err := store.read(t.Context(), row.Result.OperationID)
			testutil.FailErr(t, "read the begun record", err)
			testutil.FailErr(t, "save", store.save(t.Context(), row))
			saved, found, err := store.read(t.Context(), row.Result.OperationID)
			testutil.FailErr(t, "read the saved record", err)
			if !found || !reflect.DeepEqual(saved, row) {
				t.Fatalf("saved record = %+v; want %+v", saved, row)
			}
			if saved.Settled = false; !reflect.DeepEqual(begun, saved) {
				t.Fatalf("begun record = %+v; want %+v, unsettled", begun, row)
			}
		})
	}
}

// A follow-up with a member too many or too few is refused, and the record stays
// as it is. An outcome without one reads as it did before there were any.
func TestAnIncompleteFollowUpIsRefused(t *testing.T) {
	owed := owedByFolder()
	row := record{Result: wire.ProjectRemovalResult{OperationID: "operation", ProjectID: "project", ProjectState: "deleted", Extensions: []string{}}}
	flat, err := row.encode()
	testutil.FailErr(t, "encode the outcome alone", err)
	released, err := json.Marshal(row.Result)
	testutil.FailErr(t, "encode the released form", err)
	if flat != string(released) {
		t.Fatalf("outcome = %s; want %s", flat, released)
	}
	row.FollowUp = &owed
	whole, err := row.encode()
	testutil.FailErr(t, "encode", err)
	for _, encoded := range []string{flat, whole} {
		var read record
		testutil.FailErr(t, "decode", read.decode(encoded))
	}
	for name, change := range map[string][2]string{
		"unknown": {`"label":"notes","work_ended"`, `"label":"notes","later":1,"work_ended"`},
		"missing": {`"cleaned":false,`, ``},
		"nested":  {`"name":"Ada",`, ``},
		"null":    {`"follow_up":{`, `"follow_up":null,"other":{`},
	} {
		t.Run(name, func(t *testing.T) {
			broken := strings.Replace(whole, change[0], change[1], 1)
			if broken == whole {
				t.Fatalf("%q is not in %s", change[0], whole)
			}
			if err := new(record).decode(broken); !errors.Is(err, errFollowUpShape) {
				t.Fatalf("decode = %v; want it refused", err)
			}
		})
	}
}

// owing is an owner whose removal owes something, and the calls it makes for it.
type owing struct {
	*Owner
	held          bool
	refuse        map[string]bool
	refuseCleanUp bool
	told          []string
	cleaned       int
}

// newOwing records the follow-up in the removal and then lets after go on from there.
func newOwing(t *testing.T, o *Owner, owed FollowUp, after func(remove func(Removal))) *owing {
	t.Helper()
	w := &owing{Owner: o, refuse: map[string]bool{}}
	o.Hold = func(context.Context, string) (func(context.Context) error, func(), error) {
		w.held = true
		return func(context.Context) error { return nil }, func() { w.held = false }, nil
	}
	remove := o.Delete
	o.Delete = func(ctx context.Context, removal Removal) error {
		testutil.FailErr(t, "record what is owed", removal.Owes(owed))
		after(func(removal Removal) { testutil.FailErr(t, "remove", remove(ctx, removal)) })
		return nil
	}
	o.Tell = func(_ context.Context, _ wire.ProjectRemovalResult, owed FollowUp, chat ChatNotice) error {
		if !w.held {
			t.Errorf("chat %q is told while turns can run", chat.ChatID)
		}
		if w.refuse[chat.ChatID] {
			return errors.New("refused")
		}
		if owed.Label != "notes" || len(owed.Folders) != 2 || (chat.ChatID == "had work") != (len(chat.Workers) == 1 && len(chat.Changes) == 1) {
			t.Errorf("told %+v of %+v", chat, owed)
		}
		w.told = append(w.told, chat.ChatID)
		return nil
	}
	o.CleanUp = func(_ context.Context, _ wire.ProjectRemovalResult, paths []string) error {
		if !slices.Equal(paths, []string{"/notes"}) {
			t.Errorf("clean up %q", paths)
		}
		if w.refuseCleanUp {
			return errors.New("refused")
		}
		w.cleaned++
		return nil
	}
	return w
}

// begin removes the subject in a run of its own and waits until it ends or is cut off.
func (w *owing) begin(t *testing.T, id, rootID string) string {
	t.Helper()
	stopped := make(chan struct{})
	w.Run = func(ctx context.Context, work func(context.Context)) {
		go func() { defer close(stopped); work(context.WithoutCancel(ctx)) }()
	}
	req := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: rootID}
	_, err := w.Remove(t.Context(), id, req)
	testutil.FailErr(t, "accept", err)
	<-stopped
	return req.OperationID
}

// start does what a start of the host does.
func (w *owing) start(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "tell the chats", w.TellAll(t.Context(), func(string) (func(), error) {
		w.held = true
		return func() { w.held = false }, nil
	}))
	testutil.FailErr(t, "recover", w.Recover(t.Context()))
}

// require compares what was done so far, and whether the record is settled.
func (w *owing) require(t *testing.T, when, operation string, told []string, cleaned int, settled bool) {
	t.Helper()
	row, _, err := w.Store.read(t.Context(), operation)
	testutil.FailErr(t, "read the record", err)
	if !slices.Equal(w.told, told) || w.cleaned != cleaned || row.Settled != settled || settled != (row.FollowUp == nil) {
		t.Fatalf("%s: told %q and cleaned %d times, record = %+v; want %q, %d and settled = %v", when, w.told, w.cleaned, row, told, cleaned, settled)
	}
}

// A removal that was cut off owes its follow-up only if the subject is gone, and
// the next start does it once.
func TestTheNextStartDoesWhatARemovalOwes(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(map[bool]string{false: "before the subject went", true: "after it went"}[gone], func(t *testing.T) {
			forEachSubject(t, func(t *testing.T, o *Owner, _ *registry, id, rootID string) {
				owed := owedByFolder()
				var told []string
				if rootID == "" {
					owed.Chats = nil
				} else if gone {
					told = []string{"had work", "had none"}
				}
				w := newOwing(t, o, owed, func(remove func(Removal)) {
					if gone {
						remove(Removal{ProjectID: id, RootID: rootID})
					}
					runtime.Goexit()
				})
				operation := w.begin(t, id, rootID)
				w.require(t, "cut off", operation, nil, 0, false)
				cleaned := 0
				if gone {
					cleaned = 1
				}
				for _, when := range []string{"next start", "the one after"} {
					w.start(t)
					w.require(t, when, operation, told, cleaned, true)
				}
				result, err := o.Result(t.Context(), id, operation)
				testutil.FailErr(t, "read the outcome", err)
				requireSettled(t, result, rootID, gone)
			})
		})
	}
}

// What fails stays owed, alone: a chat that cannot be told is told once by its
// next turn or by the next start, whichever comes first.
func TestWhatFailsStaysOwed(t *testing.T) {
	for _, byTurn := range []bool{false, true} {
		t.Run(map[bool]string{false: "until a start", true: "until a turn"}[byTurn], func(t *testing.T) {
			o, reg, id := fixture(t)
			rootID := uuid.NewString()
			reg.rows[id].Roots = []project.Root{{ID: rootID}, {ID: uuid.NewString()}}
			w := newOwing(t, o, owedByFolder(), func(remove func(Removal)) { remove(Removal{ProjectID: id, RootID: rootID}) })
			w.refuse["had none"], w.refuseCleanUp = true, true
			operation := w.begin(t, id, rootID)
			w.require(t, "removal", operation, []string{"had work"}, 0, false)
			result, err := o.Result(t.Context(), id, operation)
			testutil.FailErr(t, "read the outcome", err)
			if requireSettled(t, result, rootID, true); result.FailureCode != "" {
				t.Fatalf("outcome = %+v; what is owed does not undo the removal", result)
			}
			w.start(t)
			w.require(t, "start that fails too", operation, []string{"had work"}, 0, false)
			w.refuseCleanUp = false
			testutil.FailErr(t, "recover", w.Recover(t.Context()))
			w.require(t, "cleanup", operation, []string{"had work"}, 1, false)

			w.refuse["had none"] = false
			want := []string{"had work", "had none"}
			if byTurn {
				w.held = true
				testutil.FailErr(t, "turn of a chat that was told", w.TellChat(t.Context(), id, "had work"))
				testutil.FailErr(t, "turn in another project", w.TellChat(t.Context(), uuid.NewString(), "had none"))
				w.require(t, "turns that owe nothing", operation, []string{"had work"}, 1, false)
				testutil.FailErr(t, "turn of the chat", w.TellChat(t.Context(), id, "had none"))
				w.held = false
			} else {
				busy := func(string) (func(), error) { return nil, project.ErrProjectBusy }
				testutil.FailErr(t, "start beside a turn", w.TellAll(t.Context(), busy))
				w.require(t, "start beside a turn", operation, []string{"had work"}, 1, false)
			}
			w.start(t)
			w.require(t, "told", operation, want, 1, true)
		})
	}
}

// While nobody can tell whether the subject is gone, the record keeps what it may owe.
func TestAnUnreadableSubjectKeepsTheFollowUp(t *testing.T) {
	forEachSubject(t, func(t *testing.T, o *Owner, reg *registry, id, rootID string) {
		remove := o.Delete
		cleaned := 0
		o.CleanUp = func(context.Context, wire.ProjectRemovalResult, []string) error { cleaned++; return nil }
		o.Delete = func(ctx context.Context, removal Removal) error {
			testutil.FailErr(t, "record what is owed", removal.Owes(FollowUp{Label: "notes"}))
			testutil.FailErr(t, "remove", remove(ctx, removal))
			reg.getError = errors.New("registry unavailable")
			return reg.getError
		}
		req := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: rootID}
		if _, err := o.Remove(t.Context(), id, req); !errors.Is(err, reg.getError) {
			t.Fatalf("answer = %v; want the failed read", err)
		}
		if err := o.Recover(t.Context()); !errors.Is(err, reg.getError) || cleaned != 0 {
			t.Fatalf("start = %v with %d cleanups; want the failed read", err, cleaned)
		}
		reg.getError = nil
		testutil.FailErr(t, "start again", o.Recover(t.Context()))
		if cleaned != 1 {
			t.Fatalf("cleanups = %d; want one", cleaned)
		}
	})
}

// Work that waits for the project to admit turns again runs after the release.
func TestWhatWaitsForTheReleaseRunsAfterIt(t *testing.T) {
	o, _, id := fixture(t)
	var order []string
	o.Hold = func(context.Context, string) (func(context.Context) error, func(), error) {
		return func(context.Context) error { return nil }, func() { order = append(order, "released") }, nil
	}
	remove := o.Delete
	o.Delete = func(ctx context.Context, removal Removal) error {
		removal.Released(func() { order = append(order, "after") })
		testutil.FailErr(t, "record what is owed", removal.Owes(FollowUp{}))
		return remove(ctx, removal)
	}
	o.CleanUp = func(context.Context, wire.ProjectRemovalResult, []string) error {
		order = append(order, "cleaned")
		return nil
	}
	_, err := o.Remove(t.Context(), id, wire.ProjectRemovalRequest{OperationID: uuid.NewString()})
	testutil.FailErr(t, "remove", err)
	if want := []string{"cleaned", "released", "after"}; !slices.Equal(order, want) {
		t.Fatalf("order = %q; want %q", order, want)
	}
}
