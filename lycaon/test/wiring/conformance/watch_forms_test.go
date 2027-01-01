package conformance_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/test/commandconformance"
)

var watchFormContracts = []contractCase{
	{
		Case: commandconformance.Case{
			ID: "wait-next-job", Commands: []string{"wait"}, Forms: []string{"wait:-n"},
			Program: `true & wait -n; echo "status:$?"`,
		},
		Stdout: "status:0\n",
	},
	{
		Case: commandconformance.Case{
			ID: "wait-previews", Commands: []string{"wait"},
			Forms: []string{"wait:--preview", "wait:--param", "wait:--attach", "wait:--change", "wait:--on", "wait:--key", "wait:--new", "wait:--since"},
			Program: `wait --preview --param "'worker'" "$db/records.db" "SELECT id FROM tasks WHERE kind = ?"
wait --preview --attach other="$db/records.db" "$db/records.db" "SELECT t.id FROM tasks t JOIN other.tasks o ON o.id = t.id"
wait --preview --change --on added,removed --key id "$db/records.db" "SELECT id, kind FROM tasks"
wait --preview --new --since start "$db/records.db" "SELECT seq, epoch FROM events WHERE kind = 'worker_finished'"`,
		},
		Validate: previewsAdmitted(4),
	},
	{
		Case: commandconformance.Case{
			ID: "subscribe-previews", Commands: []string{"subscribe"},
			Forms: []string{"subscribe:--preview", "subscribe:--param", "subscribe:--attach", "subscribe:--change", "subscribe:--on", "subscribe:--key", "subscribe:--new", "subscribe:--since"},
			Program: `subscribe --preview --param "'worker'" --attach other="$db/records.db" "$db/records.db" "SELECT t.id FROM tasks t JOIN other.tasks o ON o.id = t.id WHERE t.kind = ?"
subscribe --preview --change --on added,removed --key id "$db/records.db" "SELECT id, kind FROM tasks"
subscribe --preview --new --since start "$db/records.db" "SELECT seq, epoch FROM events WHERE kind = 'worker_finished'"`,
		},
		Validate: previewsAdmitted(3),
	},
	{
		Case: commandconformance.Case{
			ID: "subscribe-controls", Commands: []string{"subscribe"},
			Forms: []string{"subscribe:--repeat", "subscribe:--deliver", "subscribe:--expires", "subscribe:--pause", "subscribe:--resume", "subscribe:--stop"},
			Program: `handle=$(subscribe --repeat --deliver collect --expires 1h "$db/records.db" "SELECT id FROM tasks WHERE kind = 'worker'" | head -n 1)
subscribe --pause "$handle" >/dev/null && subscribe --resume "$handle" >/dev/null && subscribe --stop "$handle" >/dev/null && echo stopped`,
		},
		Stdout: "stopped\n",
	},
}

func previewsAdmitted(want int) func(*testing.T, runtimeObservation) {
	return func(t *testing.T, obs runtimeObservation) {
		t.Helper()
		got := 0
		for line := range strings.Lines(obs.Outcome.Stdout) {
			var preview queryengine.PreviewResult
			if err := json.Unmarshal([]byte(line), &preview); err != nil || !preview.Admitted {
				t.Errorf("preview %s: %v", line, err)
			}
			got++
		}
		if got != want {
			t.Errorf("%d previews, want %d: %s", got, want, obs.Outcome.Stderr)
		}
	}
}
