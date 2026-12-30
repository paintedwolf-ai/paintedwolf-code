package execution

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/pkg/api"
)

// A top-level host turn opens with the origin its kind declares and is refused
// for a kind that declares none; a worker child's host turn is its closeout
// whatever the kind.
func TestDurableTurnOriginFollowsDeclaredHostTurnOrigins(t *testing.T) {
	topLevel := &api.Session{ID: "session"}
	child := &api.Session{ID: "child", ParentSessionID: "session"}
	for _, kind := range api.AllMessageKindValues() {
		in := promptinput.Input{TurnKind: turnkind.HostSignal, HostSignal: &promptinput.HostSignal{Kind: kind, ID: "signal"}}
		declared, opens := kind.HostTurnOrigin()
		got, err := durableTurnOrigin(topLevel, in)
		switch {
		case opens && err != nil:
			t.Errorf("kind %q declares %q but was refused: %v", kind, declared, err)
		case opens && got != store.TurnOrigin(declared):
			t.Errorf("kind %q opened origin %q, want %q", kind, got, declared)
		case opens && !slices.Contains(store.AllTurnOriginValues(), got):
			t.Errorf("kind %q opened origin %q outside the TurnOrigin vocabulary", kind, got)
		case !opens && err == nil:
			t.Errorf("kind %q declares no host turn origin but opened %q", kind, got)
		}
		want := store.TurnOriginWorkerCloseout
		if store.TurnOrigin(declared) == store.TurnOriginWorker {
			want = store.TurnOriginWorker
		}
		if got, err := durableTurnOrigin(child, in); err != nil || got != want {
			t.Errorf("worker child kind %q = %q, %v; want %q", kind, got, err, want)
		}
	}
}
