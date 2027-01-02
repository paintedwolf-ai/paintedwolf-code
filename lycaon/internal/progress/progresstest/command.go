package progresstest

import (
	"context"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/tools"
)

// IsEdit reports arguments that Command applies.
func IsEdit(args map[string]any) bool {
	for _, key := range []string{"replace", "add", "update", "remove"} {
		if args[key] != nil {
			return true
		}
	}
	return false
}

// Command stands for a command that commits plan rows, in tests whose tools run
// no program. It takes the edit as arguments and states on the call what a
// commit of the same rows states.
func Command(store *Store) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		before, err := store.Snapshot(ctx, tc.Identity.SessionID)
		if err != nil {
			return "", err
		}
		after, err := store.Apply(ctx, tc.Identity.SessionID, editFrom(args), Turn{ID: tc.Turn.UserIntentID})
		if err != nil {
			return "", err
		}
		states := map[string]string{}
		for _, row := range before.Rows {
			states[row.ID] = row.State
		}
		if tc.Effects.Out != nil {
			advanced := false
			for _, row := range after.Snapshot.Rows {
				was, known := states[row.ID]
				if !known || was == row.State {
					continue
				}
				advanced = true
				if row.State == progress.ProgressStateDone {
					tc.Effects.Out.MarkPlanItemCompleted()
				}
			}
			tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
				out.Facts = out.Facts.WithWorkflowAdvanced(&advanced)
			})
		}
		return "plan changed", nil
	}
}

func editFrom(args map[string]any) Edit {
	items := func(key string) []Item {
		var out []Item
		rows, _ := args[key].([]any)
		for _, row := range rows {
			fields, _ := row.(map[string]any)
			label, _ := fields["label"].(string)
			state, _ := fields["state"].(string)
			out = append(out, Item{Label: label, State: state})
		}
		return out
	}
	edit := Edit{Replace: items("replace"), Add: items("add")}
	rows, _ := args["update"].([]any)
	for _, row := range rows {
		fields, _ := row.(map[string]any)
		change := Change{}
		change.ID, _ = fields["id"].(string)
		if label, ok := fields["label"].(string); ok {
			change.Label = &label
		}
		if state, ok := fields["state"].(string); ok {
			change.State = &state
		}
		edit.Update = append(edit.Update, change)
	}
	removed, _ := args["remove"].([]any)
	for _, id := range removed {
		if text, ok := id.(string); ok {
			edit.Remove = append(edit.Remove, text)
		}
	}
	return edit
}
