package approvals_test

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

type socketState string

const (
	socketLive      socketState = "live"
	socketGone      socketState = "gone"
	socketRepointed socketState = "repointed"
)

// savedSocket returns a target approved while its socket was live, then puts
// the path in state.
func savedSocket(t *testing.T, state socketState) hitl.ApprovalSocketTarget {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sr-") //nolint:usetesting // Kernel Unix socket addresses are bounded.
	testutil.FailErr(t, "socket directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listen := func(name string) string {
		path := filepath.Join(dir, name)
		listener, err := net.Listen("unix", path)
		testutil.FailErr(t, "listen", err)
		t.Cleanup(func() { _ = listener.Close() })
		return path
	}
	link := filepath.Join(dir, "service")
	testutil.FailErr(t, "link service", os.Symlink(listen("first"), link))
	approved, err := confine.ResolveSocketRequest(link)
	testutil.FailErr(t, "resolve service", err)
	owner, err := socketref.Capture(link)
	testutil.FailErr(t, "capture service", err)
	t.Cleanup(owner.Close)
	switch state {
	case socketLive:
	case socketGone:
		testutil.FailErr(t, "remove service", os.Remove(link))
	case socketRepointed:
		next := listen("second")
		testutil.FailErr(t, "unlink service", os.Remove(link))
		testutil.FailErr(t, "relink service", os.Symlink(next, link))
	}
	return hitl.ApprovalSocketTarget{ApprovedPath: approved.ApprovedPath, ResolvedPath: approved.ResolvedPath, Binding: owner.Binding()}
}

// A saved approval lists every socket it covers, each in its own state.
func TestSavedSocketApprovalListsEverySocketInItsState(t *testing.T) {
	states := []socketState{socketLive, socketGone, socketRepointed}
	sets := [][]socketState{}
	for _, first := range states {
		sets = append(sets, []socketState{first})
		for _, second := range states {
			sets = append(sets, []socketState{first, second})
		}
	}
	for _, set := range sets {
		subject := &hitl.SocketSubject{}
		gone, repointed := 0, 0
		for _, state := range set {
			subject.Targets = append(subject.Targets, savedSocket(t, state))
			switch state {
			case socketLive:
			case socketGone:
				gone++
			case socketRepointed:
				repointed++
			}
		}
		rows := approvals.ApprovalGrants([]hitl.ApprovalGrant{{
			ID: "grant", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", GrantedAt: time.Now().UTC(),
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: subject.Pattern(), Socket: subject},
		}})
		if len(rows) != 1 || len(rows[0].Subject.Targets) != len(set) {
			t.Fatalf("%v: rows = %+v", set, rows)
		}
		row := rows[0]
		if row.Subject.Title != subject.Pattern() || row.Unavailable != (gone == len(set)) || row.Repointed != (repointed > 0) {
			t.Errorf("%v: title=%q unavailable=%t repointed=%t", set, row.Subject.Title, row.Unavailable, row.Repointed)
		}
		for i, state := range set {
			details := row.Subject.Targets[i].Details
			_, isGone := details["unavailable"]
			_, isRepointed := details["repointed"]
			if details["approved_path"] != subject.Targets[i].ApprovedPath || isGone != (state == socketGone) || isRepointed != (state == socketRepointed) {
				t.Errorf("%v: target %d = %+v", set, i, details)
			}
		}
	}
}
