package shell

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
)

// peerFault answers every question about the peer's data with one cause.
type peerFault struct {
	*testHost
	cause error
}

func (h peerFault) Guard(ctx context.Context, ids []string, publish func() error) error {
	if slices.Contains(ids, "rootB") {
		return h.cause
	}
	return h.testHost.Guard(ctx, ids, publish)
}

// Every listing leaves out an object the caller cannot use, and none answers
// with a shorter list because it could not find that out.
func TestListingsAgreeOnWhatIsLeftOut(t *testing.T) {
	listings := map[string]string{
		"catalog query": "SELECT object_name FROM catalog.investigations WHERE object_type='table' ORDER BY 1",
		"schema query":  "SELECT name FROM sqlite_schema WHERE type='table' AND sql NOT LIKE 'CREATE VIRTUAL%' AND name IN ('set_own','set_seen') ORDER BY 1",
		"dot command":   ".tables set_%",
	}
	for _, tc := range []struct {
		cause error
		fails bool
	}{
		{fail(Busy, "in use"), true},
		{fail(Unreadable, "not read"), true},
		{fail(Recovery, "damaged"), true},
		{fail(BudgetExceeded, "over budget"), true},
		{context.DeadlineExceeded, true},
		{errors.New("undecided"), true},
		{fail(UnknownObject, "hidden"), false},
		{fail(Stale, "moved"), false},
		{fail(Admission, "refused"), false},
	} {
		h := graphHost(t)
		invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE set_own(n); ATTACH '"+peerPath+"' AS peer; CREATE TABLE set_seen AS SELECT count(*) AS n FROM peer.calls; DETACH peer;")
		for name, text := range listings {
			var out bytes.Buffer
			_, err := Run(t.Context(), Invocation{Args: []string{"-readonly", mainPath, text}, Broker: peerFault{h, tc.cause}, Budget: h, Stdout: &out})
			if tc.fails && (Kind(err) != Kind(tc.cause) || out.Len() != 0) || !tc.fails && (err != nil || out.String() != "set_own\n") {
				t.Errorf("%s with %s: %q %v", name, Kind(tc.cause), out.String(), err)
			}
		}
	}
}
