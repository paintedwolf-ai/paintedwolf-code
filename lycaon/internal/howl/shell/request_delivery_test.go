package shell

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

const makeRename = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) VALUES('pinned','x','better',1);"

func requestInvocation(h *testHost, q *queue, operation string, args ...string) Invocation {
	in := Invocation{Broker: h, Budget: h, Args: append([]string{mainPath}, args...), OperationID: operation, AdmitWrite: admitAll}
	if q != nil {
		in.Previews = q
	}
	return in
}

func requestHost(t *testing.T) *testHost {
	h := graphHost(t)
	h.facts["files"] = [][]any{{"a.py", "python", "sha256:a"}}
	h.facts["definitions"] = [][]any{{"x", "x", "x", "function", "a.py", int64(1), int64(1), "python"}}
	h.facts["calls"] = append(h.facts["calls"], []any{"x", "work", "a.py", int64(3), int64(0), "a", "x", "b", int64(1), "discarded", "python"})
	return h
}

// A request without room is refused by the statement that makes it, and
// nothing of its transaction is saved.
func TestRequestWithoutRoomDoesNotCommit(t *testing.T) {
	h := requestHost(t)
	q := &queue{plans: map[string]relation.Intent{}, full: fail(ReviewsFull, "full")}
	for operation, text := range map[string]string{"alone": makeRename, "transaction": "BEGIN; CREATE TABLE kept(n); " + makeRename + " COMMIT;"} {
		r, err := Run(t.Context(), requestInvocation(h, q, operation, text))
		if Kind(err) != ReviewsFull || len(r.Commits) != 0 || q.deliveries != 0 {
			t.Fatalf("%s: %+v %v", operation, r, err)
		}
	}
	q.full = nil
	if r, err := Run(t.Context(), requestInvocation(h, q, "room", makeRename)); err != nil || len(r.Commits) != 1 || q.deliveries != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	invoke(t, h, "check", 0, "", mainPath, "SELECT name FROM sqlite_schema WHERE name='kept'")
}

// A request that cannot be delivered is reported by the operation that made
// it. Every other statement and connection works as if it were not there.
func TestWaitingRequestBlocksNobodyElse(t *testing.T) {
	h := requestHost(t)
	q := &queue{plans: map[string]relation.Intent{}, fail: true}
	r, err := Run(t.Context(), requestInvocation(h, q, "maker", makeRename))
	if err == nil || len(r.Commits) != 1 {
		t.Fatalf("maker was not told: %+v %v", r, err)
	}
	for _, previews := range []*queue{q, nil} {
		r, err := Run(t.Context(), requestInvocation(h, previews, "unrelated", "CREATE TABLE IF NOT EXISTS later(n); SELECT 1;"))
		if Kind(err) != "" && Kind(err) != AlreadyPublished || len(r.Commits) == 0 {
			t.Fatalf("unrelated statement: %+v %v", r, err)
		}
	}
	q.fail = false
	before := q.deliveries
	invokePreviews(t, h, q, "SELECT 1")
	invokePreviews(t, h, q, "SELECT 1")
	if q.deliveries != before+1 || len(q.plans) != 1 {
		t.Fatalf("delivered %d times", q.deliveries-before)
	}
}

func invokePreviews(t *testing.T, h *testHost, q *queue, text string) {
	t.Helper()
	if _, err := Run(t.Context(), requestInvocation(h, q, "", text)); err != nil {
		testutil.FailErr(t, "run the previews", err)
	}
}

// A process that dies between the commit and the delivery loses no request.
// The next writable open delivers it, once.
func TestRequestSurvivesDeathBeforeDelivery(t *testing.T) {
	kinds := map[string]string{
		"rename":   makeRename,
		"retarget": "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id,preview) VALUES('pinned','a','b','c',1)",
	}
	if kind := childPhase(); kind != "" {
		h := openChildHost(t)
		h.facts = requestHost(t).facts
		in := requestInvocation(h, &queue{plans: map[string]relation.Intent{}}, "maker", kinds[kind])
		in.Broker = publicationProbe{h, func(_ string, _ int64, commit func() error) error {
			if err := commit(); err != nil {
				return err
			}
			os.Exit(interruptAfter)
			return nil
		}}
		_, err := Run(t.Context(), in)
		t.Fatal("commit not reached", err)
	}
	for kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			h := requestHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE seeded(n)")
			publicationChild(t, h, kind, interruptAfter)
			q := &queue{plans: map[string]relation.Intent{}}
			for range 3 {
				invokePreviews(t, h, q, "SELECT 1")
				if q.deliveries != 1 {
					t.Fatalf("delivered %d proposals", q.deliveries)
				}
			}
		})
	}
}
