package database

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// enter moves the chat to a stage and mode, and reads it as a new turn does.
func (c *savedChat) enter(t *testing.T, stage api.SessionPosture, mode api.SessionMode) {
	t.Helper()
	_, err := c.f.Database.ExecContext(t.Context(), "UPDATE sessions SET posture=?,mode=? WHERE id=?", stage, mode, c.f.Session)
	testutil.FailErr(t, "change stage and mode", err)
	c.sess, err = sessionstore.NewSQL(c.f.Database).Sessions.Get(t.Context(), c.f.Session)
	testutil.FailErr(t, "session", err)
}

// restart ends the engine's hold on the databases and starts another engine.
func (c *savedChat) restart(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "stop the engine", c.service.CloseDatabases())
	c.service = sessionscope.New(sessionstore.NewSQL(c.f.Database).Sessions)
	c.service.SetProjects(project.NewSQLRegistry(c.f.Database))
	c.bind(t)
}

// proposals opens the folder's proposals with what the source answers.
func (c *savedChat) proposals(t *testing.T, propose workspace.Propose) (context.Context, *workspace.Reviews, string) {
	t.Helper()
	ctx, frame, entry := c.open(t)
	reviews, err := frame.Reviews(entry.Key, databaseCacheBudget(t), propose)
	testutil.FailErr(t, "proposals", err)
	return ctx, reviews, entry.Key
}

func renames(t *testing.T, key, definition string) relation.Intent {
	t.Helper()
	in := relation.Intent{RootID: key, OperationID: "op", Statement: 1, Ordinal: 1, SnapshotID: "s", Rename: &relation.Rename{DefinitionID: definition, NewName: "Next"}}
	id, _, err := in.Outbox()
	testutil.FailErr(t, "encode", err)
	in.PlanID = id
	return in
}

func twoFiles(context.Context, relation.Intent) (relation.Preview, []string, error) {
	p := relation.Preview{Digest: "proof"}
	for _, path := range []string{"a.go", "b.go"} {
		p.Hunks = append(p.Hunks, relation.Hunk{Path: path, End: 1, Original: "X", Replacement: "Y", Digest: path})
	}
	return p, []string{"a", "b"}, nil
}

func publishing(results ...workspace.FileResult) workspace.Publish {
	return func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
		if err := prepared([]string{"first", "second"}); err != nil {
			return nil, err
		}
		if len(results) == 0 {
			panic("the engine stops here")
		}
		return results, nil
	}
}

type savedProposal struct {
	state  workspace.ReviewState
	digest string
}

func savedProposals(t *testing.T, ctx context.Context, reviews *workspace.Reviews) map[string]savedProposal {
	t.Helper()
	items, err := reviews.List(ctx)
	testutil.FailErr(t, "list", err)
	out := map[string]savedProposal{}
	for _, item := range items {
		out[item.Intent.PlanID] = savedProposal{item.State, item.Digest}
	}
	return out
}

// proposalProducers bring a new request into each state a source proposal can
// be saved in.
var proposalProducers = map[workspace.ReviewState]struct {
	propose workspace.Propose
	apply   bool
	publish workspace.Publish
}{
	workspace.ReviewPending: {propose: func(context.Context, relation.Intent) (relation.Preview, []string, error) {
		return relation.Preview{}, nil, workspace.ErrUnreadable
	}},
	workspace.ReviewRefused: {propose: func(context.Context, relation.Intent) (relation.Preview, []string, error) {
		return relation.Preview{Reason: relation.ReasonUnsafeRename}, nil, nil
	}},
	workspace.ReviewReady:       {propose: twoFiles},
	workspace.ReviewCanceled:    {propose: twoFiles},
	workspace.ReviewApplying:    {propose: twoFiles, apply: true, publish: publishing()},
	workspace.ReviewApplied:     {propose: twoFiles, apply: true, publish: publishing(workspace.FileSaved, workspace.FileSaved)},
	workspace.ReviewPartial:     {propose: twoFiles, apply: true, publish: publishing(workspace.FileSaved, workspace.FileNotSaved)},
	workspace.ReviewUnconfirmed: {propose: twoFiles, apply: true, publish: publishing(workspace.FileSaved, workspace.FileUnknown)},
	workspace.ReviewFailed:      {propose: twoFiles, apply: true, publish: publishing(workspace.FileNotSaved, workspace.FileNotSaved)},
}

// A proposal belongs to its database. In every stage and mode of the chat it is
// listed in its state, after an engine that stopped while applying as well.
// What a person may do is asked when they decide, and works from any stage.
func TestProposalsStayInEveryStageAndMode(t *testing.T) {
	c := newSavedChat(t)
	c.bind(t)
	_, err := c.run(t, "CREATE TABLE note(body)", false)
	testutil.FailErr(t, "save", err)
	c.enter(t, api.AllSessionPostureValues()[0], api.SessionModeAgent)
	plans := map[workspace.ReviewState]string{}
	for _, state := range workspace.AllReviewStateValues() {
		produce, ok := proposalProducers[state]
		if !ok {
			if state != workspace.ReviewAwaitingApproval && state != workspace.ReviewAuthorized && state != workspace.ReviewDeclined {
				t.Errorf("no producer for %q", state)
			}
			continue
		}
		ctx, reviews, key := c.proposals(t, produce.propose)
		in := renames(t, key, string(state))
		plans[state] = in.PlanID
		reviews.Enqueue(ctx, []relation.Intent{in})
		if item := savedProposals(t, ctx, reviews)[in.PlanID]; produce.apply || state == workspace.ReviewCanceled {
			func() {
				defer func() { _ = recover() }()
				_, _ = reviews.Decide(ctx, in.PlanID, item.digest, produce.apply, produce.publish)
			}()
		}
	}
	c.restart(t)
	ctx, reviews, _ := c.proposals(t, twoFiles)
	saved := savedProposals(t, ctx, reviews)
	for state, plan := range plans {
		if saved[plan].state != state {
			t.Fatalf("the proposal for %q is %q", state, saved[plan].state)
		}
	}
	for _, stage := range api.AllSessionPostureValues() {
		for _, mode := range api.AllSessionModeValues() {
			c.enter(t, stage, mode)
			ctx, reviews, _ := c.proposals(t, twoFiles)
			if got := savedProposals(t, ctx, reviews); !maps.Equal(got, saved) {
				t.Errorf("in %s and %s: %v, want %v", stage, mode, got, saved)
			}
			if mode != api.SessionModeAsk {
				continue
			}
			ready := plans[workspace.ReviewReady]
			if _, err := reviews.Decide(ctx, ready, saved[ready].digest, true, publishing(workspace.FileSaved, workspace.FileSaved)); !errors.Is(err, workspace.ErrUnavailable) {
				t.Errorf("applied in %s and %s: %v", stage, mode, err)
			}
		}
	}
	stages := api.AllSessionPostureValues()
	c.enter(t, stages[len(stages)-1], api.SessionModeAgent)
	ctx, reviews, _ = c.proposals(t, twoFiles)
	decide := func(from workspace.ReviewState, apply bool) (workspace.Review, error) {
		return reviews.Decide(ctx, plans[from], saved[plans[from]].digest, apply, publishing(workspace.FileSaved, workspace.FileSaved))
	}
	if item, err := decide(workspace.ReviewReady, true); err != nil || item.State != workspace.ReviewApplied {
		t.Errorf("apply from another stage: %q, %v", item.State, err)
	}
	if item, err := decide(workspace.ReviewPending, false); err != nil || item.State != workspace.ReviewCanceled {
		t.Errorf("cancel from another stage: %q, %v", item.State, err)
	}
	for _, state := range []workspace.ReviewState{workspace.ReviewApplying, workspace.ReviewUnconfirmed} {
		item, err := reviews.Reconcile(ctx, plans[state], saved[plans[state]].digest, func(context.Context, string) (bool, bool) { return true, true })
		if err != nil || item.State != workspace.ReviewApplied {
			t.Errorf("check %q from another stage: %q, %v", state, item.State, err)
		}
	}
}

// A full list of undecided proposals refuses another in every stage, and none
// of them is lost to it.
func TestFullProposalListIsFullInEveryStage(t *testing.T) {
	c := newSavedChat(t)
	c.bind(t)
	_, err := c.run(t, "CREATE TABLE note(body)", false)
	testutil.FailErr(t, "save", err)
	c.enter(t, api.AllSessionPostureValues()[0], api.SessionModeAgent)
	ctx, reviews, key := c.proposals(t, twoFiles)
	var waiting []relation.Intent
	for !errors.Is(reviews.Admit(ctx, append(waiting, renames(t, key, "one more"))), workspace.ErrReviewsFull) {
		waiting = append(waiting, renames(t, key, fmt.Sprint("definition-", len(waiting))))
	}
	if left := reviews.Enqueue(ctx, waiting); len(waiting) == 0 || len(left) != 0 {
		t.Fatalf("%d of %d requests were not stored", len(left), len(waiting))
	}
	saved := savedProposals(t, ctx, reviews)
	for _, stage := range api.AllSessionPostureValues() {
		c.enter(t, stage, api.SessionModeAgent)
		ctx, reviews, key := c.proposals(t, twoFiles)
		if err := reviews.Admit(ctx, []relation.Intent{renames(t, key, "another")}); !errors.Is(err, workspace.ErrReviewsFull) {
			t.Errorf("in %s a full list admits another: %v", stage, err)
		}
		if got := savedProposals(t, ctx, reviews); len(got) != len(waiting) || !maps.Equal(got, saved) {
			t.Errorf("in %s %d of %d proposals are left", stage, len(got), len(waiting))
		}
	}
}
