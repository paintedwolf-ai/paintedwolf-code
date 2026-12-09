package watch

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
)

// The folded-name read inside the write returns NameTakenError for every
// spelling of a held name; a refusal from the unique index itself maps to the
// generic store conflict, never to a name decision.
func TestStandingNameConflictsAreTyped(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	create := func(name string) (StandingWatch, error) {
		return h.engine.Create(ctx, h.ownerID, StandingWatchInput{
			ProjectID: h.projectID, Name: name, Prompt: "check",
			Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
		})
	}
	held, err := create("Nightly build")
	if err != nil {
		t.Fatalf("create held name: %v", err)
	}
	other, err := create("Other watch")
	if err != nil {
		t.Fatalf("create other name: %v", err)
	}
	for _, spelling := range []string{held.Name, strings.ToUpper(held.Name), strings.ToLower(held.Name)} {
		var nameErr *NameTakenError
		if _, err := create(spelling); !errors.As(err, &nameErr) {
			t.Fatalf("create %q: %v, want NameTakenError", spelling, err)
		}
	}

	_, indexErr := h.db.ExecContext(ctx, `UPDATE standing_watch_settings SET name_folded = ? WHERE watch_id = ?`,
		foldStandingName(held.Name), other.WatchID)
	err = db.UniqueConflict(indexErr)
	var nameErr *NameTakenError
	if !errors.Is(err, db.ErrUniqueConflict) || errors.As(err, &nameErr) {
		t.Fatalf("index refusal mapped to %v, want db.ErrUniqueConflict", err)
	}
}

// Every standing-settings write surfaces an index refusal as the generic store
// conflict and leaves the stored watch unchanged. A unique index on prompt
// stands in for a constraint the typed reads before the write do not check.
func TestStandingWritesReportIndexRefusalsAsStoreConflicts(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	timer := []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}}
	gate := awaitstore.Condition{Kind: "git_ref", Root: "repo", Ref: "refs/heads/main"}
	plain, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{
		ProjectID: h.projectID, Name: "Plain", Prompt: "plain prompt", Conditions: timer,
	})
	if err != nil {
		t.Fatalf("create plain: %v", err)
	}
	gated, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{
		ProjectID: h.projectID, Name: "Gated", Prompt: "gated prompt", Gate: &gate, Conditions: timer,
	})
	if err != nil {
		t.Fatalf("create gated: %v", err)
	}
	if _, err := h.db.ExecContext(ctx, `CREATE UNIQUE INDEX test_standing_prompt ON standing_watch_settings(project_id, prompt)`); err != nil {
		t.Fatalf("create prompt index: %v", err)
	}

	draftRaw, err := h.execTool(ctx, "watch", map[string]any{
		"conditions": []any{map[string]any{"kind": "git_ref", "root": "repo", "ref": "refs/heads/main"}},
		"standing":   map[string]any{"name": "Plain v2", "prompt": gated.Prompt, "replaces": plain.WatchID},
	}, "replaces-draft")
	if err != nil {
		t.Fatalf("register replaces draft: %v", err)
	}
	var draft RegisterReceipt
	if err := json.Unmarshal([]byte(draftRaw), &draft); err != nil {
		t.Fatalf("decode replaces draft: %v", err)
	}

	writes := map[string]func() error{
		"insert": func() error {
			_, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{
				ProjectID: h.projectID, Name: "Third", Prompt: plain.Prompt, Conditions: timer,
			})
			return err
		},
		"update without gate": func() error {
			_, err := h.engine.Update(ctx, h.ownerID, h.projectID, plain.WatchID, plain.Revision,
				StandingWatchPatch{Prompt: &gated.Prompt})
			return err
		},
		"update keeping gate": func() error {
			_, err := h.engine.Update(ctx, h.ownerID, h.projectID, gated.WatchID, gated.Revision,
				StandingWatchPatch{Prompt: &plain.Prompt})
			return err
		},
		"keep replacing": func() error {
			_, _, err := h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", draft.Handle, StandingWatchInput{}, plain.Revision)
			return err
		},
	}
	for name, write := range writes {
		err := write()
		var nameErr *NameTakenError
		if !errors.Is(err, db.ErrUniqueConflict) || errors.As(err, &nameErr) {
			t.Fatalf("%s: %v, want db.ErrUniqueConflict", name, err)
		}
	}
	for _, want := range []StandingWatch{plain, gated} {
		got, err := h.engine.Get(ctx, h.projectID, want.WatchID)
		if err != nil {
			t.Fatalf("get %s: %v", want.Name, err)
		}
		if got.Prompt != want.Prompt || got.Revision != want.Revision {
			t.Fatalf("%s changed after refused writes: prompt %q revision %d", want.Name, got.Prompt, got.Revision)
		}
	}
}
