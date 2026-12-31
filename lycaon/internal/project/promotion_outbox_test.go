package project_test

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

type failableProjectOutbox struct {
	*eventoutbox.Outbox
	fail error
}

func (o *failableProjectOutbox) EnqueueProjectTx(ctx context.Context, tx *sql.Tx, projectID string, event any) error {
	return errors.Join(o.Outbox.EnqueueProjectTx(ctx, tx, projectID, event), o.fail)
}

// Every promotion write is one commit with its event, and is refused in every
// state it does not belong to.
func TestPromotionWritesCommitWithTheirEventAndOnlyInTheirState(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	store := testdbfixture.Open(t, "promotion.db")
	reg := project.NewSQLRegistry(store)
	outbox := &failableProjectOutbox{Outbox: eventoutbox.New(store, events.NewMemoryHub())}
	reg.SetEventOutbox(outbox)
	p, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	_, err = reg.CreatePromotion(ctx, p.ID, t.TempDir(), false)
	testutil.FailErr(t, "create promotion", err)

	const identity = "dev=42&ino=9001"
	advance := func(from, to project.PromotionPhase) func() error {
		return func() error {
			_, err := reg.AdvancePromotion(ctx, p.ID, from, to, "source", "manifest", project.PromotionRecoveryNone)
			return err
		}
	}
	// allowed lists the positions in the run at which each write is valid.
	writes := []struct {
		name    string
		run     func() error
		allowed []int
	}{
		{"staged", advance(project.PromotionQueued, project.PromotionStaged), []int{0}},
		{"installed", advance(project.PromotionStaged, project.PromotionInstalled), []int{1}},
		{"committed", func() error { _, err := reg.CommitPromotion(ctx, p.ID, identity); return err }, []int{2}},
		{"deleted", func() error { return reg.DeletePromotion(ctx, p.ID) }, []int{3}},
		{"canceled", func() error { _, err := reg.CancelPromotion(ctx, p.ID); return err }, []int{0, 1, 2}},
	}
	type state struct {
		promotion *project.Promotion
		events    []string
	}
	read := func() state {
		t.Helper()
		current, err := reg.Get(ctx, p.ID)
		testutil.FailErr(t, "read project", err)
		rows, err := store.QueryContext(ctx, `SELECT data_json FROM event_outbox WHERE project_id = ? AND topic = 'project' ORDER BY id`, p.ID)
		testutil.FailErr(t, "read events", err)
		defer func() { _ = rows.Close() }()
		out := state{promotion: current.Promotion}
		for rows.Next() {
			var event string
			testutil.FailErr(t, "scan event", rows.Scan(&event))
			out.events = append(out.events, event)
		}
		testutil.FailErr(t, "read events", rows.Err())
		return out
	}
	requireRefused := func(name string, run func() error, want ...error) {
		t.Helper()
		before := read()
		if err := run(); !slices.ContainsFunc(want, func(target error) bool { return errors.Is(err, target) }) {
			t.Fatalf("%s error = %v want one of %v", name, err, want)
		}
		if after := read(); !reflect.DeepEqual(before, after) {
			t.Fatalf("refused %s changed %#v to %#v", name, before, after)
		}
	}
	for position := range 5 {
		for _, write := range writes {
			if !slices.Contains(write.allowed, position) {
				requireRefused(write.name, write.run, project.ErrPromotionPhase, project.ErrPromotionNotFound)
			}
		}
		if position == 4 {
			break
		}
		write := writes[position]
		outbox.fail = errors.New("outbox unavailable")
		requireRefused(write.name, write.run, outbox.fail)
		outbox.fail = nil
		before := read()
		testutil.FailErr(t, write.name, write.run())
		after := read()
		if len(after.events) != len(before.events)+1 {
			t.Fatalf("%s wrote %d events want 1", write.name, len(after.events)-len(before.events))
		}
		if event := after.events[len(after.events)-1]; strings.Contains(event, identity) {
			t.Fatalf("%s announced a folder's identity: %s", write.name, event)
		}
	}

	// CancelPromotion is allowed at positions 0 (queued), 1 (staged), and 2
	// (installed). For each, verify event-store failure leaves state unchanged
	// and success writes exactly one event while removing the promotion.
	for _, cancelAt := range []int{0, 1, 2} {
		fresh, err := reg.Create(ctx, project.CreateParams{Draft: true})
		testutil.FailErr(t, "create fresh draft for cancel", err)
		_, err = reg.CreatePromotion(ctx, fresh.ID, t.TempDir(), false)
		testutil.FailErr(t, "create promotion for cancel", err)
		if cancelAt >= 1 {
			_, err = reg.AdvancePromotion(ctx, fresh.ID, project.PromotionQueued, project.PromotionStaged, "source", "manifest", project.PromotionRecoveryNone)
			testutil.FailErr(t, "advance to staged", err)
		}
		if cancelAt >= 2 {
			_, err = reg.AdvancePromotion(ctx, fresh.ID, project.PromotionStaged, project.PromotionInstalled, "source", "manifest", project.PromotionRecoveryNone)
			testutil.FailErr(t, "advance to installed", err)
		}
		readFresh := func() state {
			t.Helper()
			current, err := reg.Get(ctx, fresh.ID)
			testutil.FailErr(t, "read fresh project", err)
			rows, err := store.QueryContext(ctx, `SELECT data_json FROM event_outbox WHERE project_id = ? AND topic = 'project' ORDER BY id`, fresh.ID)
			testutil.FailErr(t, "read fresh events", err)
			defer func() { _ = rows.Close() }()
			out := state{promotion: current.Promotion}
			for rows.Next() {
				var event string
				testutil.FailErr(t, "scan fresh event", rows.Scan(&event))
				out.events = append(out.events, event)
			}
			testutil.FailErr(t, "read fresh events", rows.Err())
			return out
		}
		beforeFail := readFresh()
		outbox.fail = errors.New("outbox unavailable")
		if _, err := reg.CancelPromotion(ctx, fresh.ID); !errors.Is(err, outbox.fail) {
			t.Fatalf("cancel at position %d error = %v want %v", cancelAt, err, outbox.fail)
		}
		if afterFail := readFresh(); !reflect.DeepEqual(beforeFail, afterFail) {
			t.Fatalf("failed cancel at position %d changed %#v to %#v", cancelAt, beforeFail, afterFail)
		}
		outbox.fail = nil
		beforeCancel := readFresh()
		canceled, err := reg.CancelPromotion(ctx, fresh.ID)
		testutil.FailErr(t, "cancel promotion", err)
		if canceled.Promotion != nil {
			t.Fatalf("cancel at position %d left promotion %#v", cancelAt, canceled.Promotion)
		}
		afterCancel := readFresh()
		if afterCancel.promotion != nil {
			t.Fatalf("stored promotion remained after cancel at position %d: %#v", cancelAt, afterCancel.promotion)
		}
		if len(afterCancel.events) != len(beforeCancel.events)+1 {
			t.Fatalf("cancel at position %d wrote %d events want 1", cancelAt, len(afterCancel.events)-len(beforeCancel.events))
		}
		if event := afterCancel.events[len(afterCancel.events)-1]; strings.Contains(event, identity) {
			t.Fatalf("cancel at position %d announced a folder's identity: %s", cancelAt, event)
		}
	}
}
