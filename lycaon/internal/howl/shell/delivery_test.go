package shell

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type publicationBarrier struct {
	*testHost
	committed bool
	deny      bool
}

func (b *publicationBarrier) Open(ctx context.Context, path string, ro bool) (*Lease, error) {
	l, err := b.testHost.Open(ctx, path, ro)
	if err != nil {
		return l, err
	}
	l.Publish = func(_ context.Context, _ int64, commit func() error) error {
		if b.deny {
			return ErrQuota
		}
		if err := commit(); err != nil {
			return err
		}
		b.committed = true
		return nil
	}
	return l, nil
}

type claimOutput struct {
	bytes.Buffer
	host *publicationBarrier
}

func (out *claimOutput) Write(b []byte) (int, error) {
	if !out.host.committed {
		return 0, errors.New("uncommitted claim")
	}
	return out.Buffer.Write(b)
}

func TestPublicationOwnsClaimOutput(t *testing.T) {
	h := fixtureHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE jobs(i INTEGER PRIMARY KEY)")
	for _, tc := range []struct {
		id, sql, want string
		deny          bool
	}{
		{"storage refusal", "INSERT INTO jobs VALUES(1) RETURNING i", "", true},
		{"rollback", "BEGIN;INSERT INTO jobs VALUES(1) RETURNING i; SELECT changes();ROLLBACK", "", false},
		{"savepoint", "BEGIN;INSERT INTO jobs VALUES(1) RETURNING i;SAVEPOINT s;INSERT INTO jobs VALUES(2) RETURNING i;ROLLBACK TO s;COMMIT", "1\n", false},
		{"automatic", "INSERT INTO jobs VALUES(2) RETURNING i", "2\n", false},
	} {
		host := &publicationBarrier{testHost: h, deny: tc.deny}
		output := &claimOutput{host: host}
		result, err := Run(t.Context(), Invocation{Broker: host, Budget: h, Args: []string{mainPath, tc.sql}, Stdout: output, OperationID: tc.id, AdmitWrite: func(context.Context, Write) error { return nil }})
		if (err != nil) != tc.deny || output.String() != tc.want || host.committed != (tc.want != "") || h.bytes != 0 {
			t.Fatalf("%s %v %+v %q held=%d", tc.id, err, result, output.String(), h.bytes)
		}
	}
	invoke(t, h, "check", 0, "1\n2\n", mainPath, "SELECT i FROM jobs ORDER BY i")
}

// Use two real SQLite connections. The first writer owns the lock while the
// second tries the same conditional claim against the same generation.
func TestCompetingClaims(t *testing.T) {
	h := fixtureHost(t)
	ctx := t.Context()
	invoke(t, h, "seed", 0, "", mainPath, "BEGIN;CREATE TABLE tasks(id INTEGER PRIMARY KEY,owner TEXT);INSERT INTO tasks VALUES(99,NULL);COMMIT")
	open := func(id string, out *bytes.Buffer) *session {
		t.Helper()
		s, err := openWorkspace(ctx, Invocation{Broker: h, Budget: h, OperationID: id, Stdout: out, Stderr: io.Discard, AdmitWrite: func(context.Context, Write) error { return nil }}, mainPath, false)
		testutil.FailErr(t, "open workspace", err)
		t.Cleanup(func() {
			if err := s.close(t.Context()); err != nil {
				t.Error(err)
			}
		})
		s.opts, err = Parse([]string{mainPath})
		testutil.FailErr(t, "parse", err)
		return s
	}
	var a, b bytes.Buffer
	winner, loser := open("a", &a), open("b", &b)
	if winner.store.generations["main"] != 1 || loser.store.generations["main"] != 1 {
		t.Fatal("different bases")
	}
	claim := func(id string) string {
		return "UPDATE tasks SET owner='" + id + "' WHERE owner IS NULL RETURNING id,owner;"
	}
	if err := winner.script(ctx, strings.NewReader("BEGIN;"+claim("a"))); err != nil || a.Len() != 0 {
		t.Fatalf("premature claim %q %v", a.String(), err)
	}
	if err := loser.script(ctx, strings.NewReader(claim("b"))); err == nil || b.Len() != 0 || len(loser.result.Commits) != 0 {
		t.Fatalf("conflicting claim %q %v", b.String(), err)
	}
	if err := winner.script(ctx, strings.NewReader("COMMIT")); err != nil || a.String() != "99|a\n" || len(winner.result.Commits) != 1 {
		t.Fatalf("settlement %q %v", a.String(), err)
	}
	if receipt := winner.result.Commits[0]; !receipt.AffectedKnown || receipt.Affected != 1 || receipt.Generation != 2 {
		t.Fatal(receipt)
	}
	retry := invoke(t, h, "b-retry", 0, "0\na\n", mainPath, claim("b")+" SELECT changes(); SELECT owner FROM tasks;")
	if len(retry.Commits) != 1 || !retry.Commits[0].AffectedKnown || retry.Commits[0].Affected != 0 || retry.Commits[0].Generation != 3 {
		t.Fatal(retry)
	}
}
