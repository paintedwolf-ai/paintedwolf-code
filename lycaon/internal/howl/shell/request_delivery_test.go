package shell

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

const makeRename = "INSERT INTO rename_requests VALUES('pinned','x','better');"

func requestInvocation(h *testHost, q *queue, operation string, args ...string) Invocation {
	in := Invocation{Broker: h, Budget: h, Args: append([]string{mainPath}, args...), OperationID: operation, AdmitWrite: admitAll}
	if q != nil {
		in.Previews = q
	}
	return in
}

// A request without room is refused by the statement that makes it, and
// nothing of its transaction is saved.
func TestRequestWithoutRoomDoesNotCommit(t *testing.T) {
	h := graphHost(t)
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
	h := graphHost(t)
	q := &queue{plans: map[string]relation.Intent{}, fail: true}
	r, err := Run(t.Context(), requestInvocation(h, q, "maker", makeRename))
	if err == nil || len(r.Commits) != 1 {
		t.Fatalf("maker was not told: %+v %v", r, err)
	}
	reader, err := OpenSession(t.Context(), requestInvocation(h, nil, "python"), false)
	testutil.FailErr(t, "open connection", err)
	testutil.FailErr(t, "stage", reader.Close())
	hostRequest := requestInvocation(h, nil, "host")
	hostRequest.ApplyRequests = func(context.Context, []HostRequest) error { return errors.New("host store closed") }
	reader, err = OpenSession(t.Context(), hostRequest, false)
	testutil.FailErr(t, "open connection", err)
	if err := reader.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "a"}}); err == nil {
		t.Fatal("maker was not told")
	}
	testutil.FailErr(t, "close", reader.Close())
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
	kinds := map[string]func(t *testing.T, in Invocation) error{
		"rename": func(t *testing.T, in Invocation) error {
			in.Args = append(in.Args, makeRename)
			_, err := Run(t.Context(), in)
			return err
		},
		"retarget": func(t *testing.T, in Invocation) error {
			in.Args = append(in.Args, "INSERT INTO retarget_requests VALUES('pinned','a','b','c')")
			_, err := Run(t.Context(), in)
			return err
		},
		"host": func(t *testing.T, in Invocation) error {
			r, err := OpenSession(t.Context(), in, false)
			if err != nil {
				return err
			}
			return errors.Join(r.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "a"}}), r.Close())
		},
	}
	unreached := func(context.Context, []HostRequest) error { return errors.New("delivered by the dead process") }
	if kind := childPhase(); kind != "" {
		h := openChildHost(t)
		h.facts = graphHost(t).facts
		in := requestInvocation(h, &queue{plans: map[string]relation.Intent{}}, "maker")
		in.ApplyRequests = unreached
		in.Broker = publicationProbe{h, func(_ string, _ int64, commit func() error) error {
			if err := commit(); err != nil {
				return err
			}
			os.Exit(interruptAfter)
			return nil
		}}
		t.Fatal("commit not reached", kinds[kind](t, in))
	}
	for kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			h := graphHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE seeded(n)")
			publicationChild(t, h, kind, interruptAfter)
			q, applied := &queue{plans: map[string]relation.Intent{}}, 0
			for range 3 {
				in := requestInvocation(h, q, "", "SELECT 1")
				in.ApplyRequests = func(_ context.Context, requests []HostRequest) error { applied += len(requests); return nil }
				_, err := Run(t.Context(), in)
				testutil.FailErr(t, "open", err)
				if q.deliveries+applied != 1 {
					t.Fatalf("delivered %d proposals and %d host requests", q.deliveries, applied)
				}
			}
		})
	}
}
