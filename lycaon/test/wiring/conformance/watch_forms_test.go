package conformance_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/test/commandconformance"
)

const watchedDatabases = `sqlite3 "$db/watched.db" "CREATE TABLE tasks(id INTEGER PRIMARY KEY, done INTEGER); INSERT INTO tasks VALUES(1,0),(2,1)"; sqlite3 "$db/other.db" "CREATE TABLE names(id INTEGER PRIMARY KEY, name TEXT); INSERT INTO names VALUES(2,'two')"; `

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
			ID: "wait-previews", Commands: []string{"sqlite3", "wait"},
			Forms: []string{"wait:--preview", "wait:--param", "wait:--attach", "wait:--change", "wait:--on", "wait:--key", "wait:--new", "wait:--since"},
			Program: watchedDatabases + `wait --preview --param 1 "$db/watched.db" "SELECT id FROM tasks WHERE done = ?"
wait --preview --attach other="$db/other.db" "$db/watched.db" "SELECT t.id FROM tasks t JOIN other.names n ON n.id = t.id"
wait --preview --change --on added,updated --key id "$db/watched.db" "SELECT id, done FROM tasks"
wait --preview --new --since start "$db/records.db" "SELECT seq, epoch FROM events WHERE kind = 'worker_finished'"`,
		},
		Validate: previewsAdmitted(4),
	},
	{
		Case: commandconformance.Case{
			ID: "subscribe-previews", Commands: []string{"sqlite3", "subscribe"},
			Forms: []string{"subscribe:--preview", "subscribe:--param", "subscribe:--attach", "subscribe:--change", "subscribe:--on", "subscribe:--key", "subscribe:--new", "subscribe:--since"},
			Program: watchedDatabases + `subscribe --preview --param 1 --attach other="$db/other.db" "$db/watched.db" "SELECT t.id FROM tasks t JOIN other.names n ON n.id = t.id WHERE t.done = ?"
subscribe --preview --change --on added,updated --key id "$db/watched.db" "SELECT id, done FROM tasks"
subscribe --preview --new --since start "$db/records.db" "SELECT seq, epoch FROM events WHERE kind = 'worker_finished'"`,
		},
		Validate: previewsAdmitted(3),
	},
	{
		Case: commandconformance.Case{
			ID: "subscribe-controls", Commands: []string{"sqlite3", "subscribe"},
			Forms: []string{"subscribe:--repeat", "subscribe:--deliver", "subscribe:--expires", "subscribe:--pause", "subscribe:--resume", "subscribe:--stop"},
			Program: watchedDatabases + `handle=$(subscribe --repeat --deliver collect --expires 1h "$db/watched.db" "SELECT id FROM tasks WHERE done = 2" | head -n 1)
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
