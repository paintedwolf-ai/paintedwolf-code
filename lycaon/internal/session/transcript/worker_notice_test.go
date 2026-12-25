package transcript

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type noticeStore struct {
	Transcript
	written []api.Message
	ref     api.WorkerResultRef
	refuse  error
}

func (s *noticeStore) AppendWorkerNotice(_ context.Context, _ string, msg api.Message, ref api.WorkerResultRef) (api.Message, error) {
	s.ref = ref
	if s.refuse != nil {
		return api.Message{}, s.refuse
	}
	msg.Seq = 7
	s.written = append(s.written, msg)
	return msg, nil
}

type stampedRun struct{ err error }

func (r stampedRun) StampMessages(_ context.Context, _ string, msgs []api.Message) error {
	for i := range msgs {
		msgs[i].WorkflowRunID = "run"
	}
	return r.err
}

// A worker's notice is appended like every other message: it carries the active
// workflow run, and one that is refused reaches nobody.
func TestAWorkerNoticeIsStampedAndReturnedOnlyWhenStored(t *testing.T) {
	refused, unread := errors.New("notice no longer pending"), errors.New("workflow read failed")
	ref := api.WorkerResultRef{JobID: "job", ResultID: "result", Attempt: 2}
	for name, tc := range map[string]struct{ refuse, stamp, want error }{
		"stored":                {},
		"refused by the store":  {refuse: refused, want: refused},
		"run could not be read": {stamp: unread, want: unread},
	} {
		t.Run(name, func(t *testing.T) {
			repos := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			notices := &noticeStore{Transcript: repos.Transcript, refuse: tc.refuse}
			svc := New(repos.Sessions, notices, repos.Turns, repos.People, nil)
			svc.SetWorkflow(&WorkflowDomains{Transcript: stampedRun{err: tc.stamp}})

			saved, err := svc.AppendWorkerNotice(t.Context(), sess.ID, api.Message{ID: "notice", Role: api.MessageRoleUser, Content: "done"}, ref)
			if !errors.Is(err, tc.want) {
				t.Fatalf("append = %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				if saved.ID != "" || len(notices.written) != 0 {
					t.Fatalf("a refused notice was returned or stored: %+v, %+v", saved, notices.written)
				}
				return
			}
			if len(notices.written) != 1 || notices.written[0].WorkflowRunID != "run" || notices.ref != ref {
				t.Fatalf("stored %+v for %+v", notices.written, notices.ref)
			}
			if saved.ID != "notice" || saved.WorkflowRunID != "run" || saved.Seq != 7 {
				t.Fatalf("returned %+v, want the stored message", saved)
			}
		})
	}
}
