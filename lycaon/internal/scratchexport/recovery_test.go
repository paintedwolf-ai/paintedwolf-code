package scratchexport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A result that was ready when the host stopped becomes visible only if the
// session may still write it. A denial is final and leaves no file.
func TestRecoveryAsksBeforeAFileBecomesVisible(t *testing.T) {
	for name, authorize := range map[string]RecoveryAuthorizer{"denied": denyRecovery, "nobody to ask": nil} {
		t.Run(name, func(t *testing.T) {
			f := newExportFixture(t)
			pub := f.publisher(4096)
			req := f.request("inv", "out.txt", "content")
			f.publishUntilCrash(pub, req, "after_ready_intent")
			f.recoverSession(pub, authorize)
			if _, there := f.saved("out.txt"); there || len(f.staged()) != 0 || len(f.intents()) != 0 {
				t.Fatalf("file there=%t staged=%v intents=%v", there, f.staged(), f.intents())
			}
			outcome, found := f.outcome("inv")
			if !found || outcome.Succeeded || outcome.ErrorCode != ErrorCode(ErrWriteNotAuthorized).String() {
				t.Fatalf("outcome found=%t %+v", found, outcome)
			}
			// The reply prepared for a saved file must not be replayed.
			if strings.Contains(outcome.ResponseBody, `"saved"`) {
				t.Fatalf("a denied export replies %s", outcome.ResponseBody)
			}
			f.recoverSession(pub, allowRecovery)
			if _, err := pub.Publish(t.Context(), req); !errors.Is(err, ErrRecordedExportFailed) {
				t.Fatalf("repeated call after the denial = %v", err)
			}
		})
	}
}

// A permission check that did not finish is no answer, whether recovery was
// stopped or the check failed: nothing is decided, and the next start asks again.
func TestRecoveryWithoutAnAnswerDecidesNothing(t *testing.T) {
	unread := errors.New("database unavailable")
	for name, tc := range map[string]struct {
		stop         bool
		answer, want error
	}{
		"stopped":      {stop: true, answer: ErrWriteNotAuthorized, want: context.Canceled},
		"check failed": {answer: unread, want: unread},
	} {
		t.Run(name, func(t *testing.T) {
			f := newExportFixture(t)
			pub := f.publisher(4096)
			f.publishUntilCrash(pub, f.request("inv", "out.txt", "content"), "after_ready_intent")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := pub.Recover(ctx, f.at.meta, f.at.scratch, testSession, func(context.Context, string, scratch.Destination) error {
				if tc.stop {
					cancel()
				}
				return tc.answer
			})
			if !errors.Is(err, tc.want) || errors.Is(err, ErrWriteNotAuthorized) {
				t.Fatalf("recovery = %v, want %v", err, tc.want)
			}
			if _, found := f.outcome("inv"); found {
				t.Fatal("recovery without an answer recorded an outcome")
			}
			if _, there := f.saved("out.txt"); there {
				t.Fatal("recovery without an answer made the file visible")
			}
			f.recoverSession(pub, allowRecovery)
			if content, _ := f.saved("out.txt"); content != "content" {
				t.Fatalf("content after the next start = %q", content)
			}
		})
	}
}

// Whoever refuses an export that stopped just before its file became visible,
// the record gives the reason of the refusal.
func TestRefusalOfAnInterruptedExportKeepsItsReason(t *testing.T) {
	for _, cause := range []error{ErrOperationUnfinished, ErrInvalidFormat, ErrWriteNotAuthorized} {
		f := newExportFixture(t)
		pub := f.publisher(4096)
		req := f.request("inv", "out.txt", "content")
		f.publishUntilCrash(pub, req, "after_ready_intent")
		outcome, err := (&Service{Publisher: pub}).Refuse(t.Context(), req, cause)
		testutil.FailErr(t, "refuse", err)
		if _, there := f.saved("out.txt"); there || outcome.Succeeded || outcome.ErrorCode != ErrorCode(cause).String() {
			t.Fatalf("refused for %v: file there=%t, outcome %+v", cause, there, outcome)
		}
	}
}

// A failure that was recorded and reported stays one, although the staged file
// is still there when the host starts again.
func TestRecordedFailureIsNeverPublishedLater(t *testing.T) {
	f := newExportFixture(t)
	pub := f.publisher(4096)
	req := f.request("inv", "out.txt", "content")
	asked := 0
	req.AuthorizeWrite = func(ctx context.Context, dest scratch.Destination) error {
		if asked++; asked > 1 {
			return denyWrite(ctx, dest)
		}
		return nil
	}
	f.publishUntilCrash(pub, req, "after_failed_outcome")
	if len(f.staged()) != 1 {
		t.Fatalf("staged = %v, want the file of the failed export", f.staged())
	}
	f.recoverSession(pub, allowRecovery)
	if _, there := f.saved("out.txt"); there || len(f.staged()) != 0 || len(f.intents()) != 0 {
		t.Fatalf("file there=%t staged=%v intents=%v", there, f.staged(), f.intents())
	}
}

// Recovery settles every export of the session, one failure notwithstanding,
// and leaves other sessions' exports alone.
func TestRecoverySettlesEachExportOnItsOwn(t *testing.T) {
	f := newExportFixture(t)
	pub := f.publisher(4096)
	for _, inv := range []string{"inv-a", "inv-b", "inv-c"} {
		f.publishUntilCrash(pub, f.request(inv, inv+".txt", inv), "after_ready_intent")
	}
	other := f.request("inv-other", "other.txt", "other")
	other.SessionID = "sess-other"
	f.publishUntilCrash(pub, other, "after_ready_intent")
	f.recoverSession(pub, func(_ context.Context, _ string, dest scratch.Destination) error {
		if dest.RelPath == "inv-b.txt" {
			return ErrWriteNotAuthorized
		}
		return nil
	})
	var saved []string
	for _, name := range f.entries(f.at.scratch) {
		if strings.HasSuffix(name, ".txt") {
			saved = append(saved, name)
		}
	}
	if !slices.Equal(saved, []string{"inv-a.txt", "inv-c.txt"}) || len(f.intents()) != 1 {
		t.Fatalf("saved=%v intents=%v", saved, f.intents())
	}
}

// An export knows its file by what it is, not by its path or its bytes. A file
// someone else put in its place is neither published, claimed, nor deleted.
func TestRecoveryNeverTouchesAnotherFile(t *testing.T) {
	const dest, content = "out.txt", "content"
	for _, tc := range []struct{ stage, replaced string }{
		{"after_stage", "staged"},
		{"after_ready_intent", "staged"},
		{"after_ready_intent", dest},
		{"after_rename", dest},
	} {
		t.Run(tc.stage+" "+tc.replaced, func(t *testing.T) {
			f := newExportFixture(t)
			pub := f.publisher(4096)
			f.publishUntilCrash(pub, f.request("inv", dest, content), tc.stage)
			path := tc.replaced
			if path == "staged" {
				path = filepath.Join(stageSubdir, f.staged()[0])
			}
			f.put("replacement", content)
			testutil.FailErr(t, "replace "+path, os.Rename(filepath.Join(f.at.scratch, "replacement"), filepath.Join(f.at.scratch, path)))
			f.recoverSession(pub, allowRecovery)
			if outcome, found := f.outcome("inv"); !found || outcome.Succeeded {
				t.Fatalf("outcome found=%t %+v, want a failure", found, outcome)
			}
			if got, there := f.saved(path); !there || got != content {
				t.Fatalf("the other file: there=%t %q", there, got)
			}
			if _, there := f.saved(dest); there != (path == dest) {
				t.Fatalf("file at the destination = %t", there)
			}
			if got := f.inspect(dest); got.Found && !got.Mutated {
				t.Fatalf("another file is taken for the saved result: %+v", got)
			}
		})
	}
}

// Everything that is written can be read back. A failure whose reply does not
// fit in a record keeps the failure, and an export whose records cannot be
// written saves nothing.
func TestOversizeRepliesNeverLoseTheOutcome(t *testing.T) {
	huge := strings.Repeat("x", maxRecordBytes)
	for _, recorderDown := range []bool{false, true} {
		f := newExportFixture(t)
		f.outcomes.fail.Store(recorderDown)
		pub := f.publisher(4096)
		refused := f.request("inv-refused", "missing/out.txt", "content")
		refused.FallbackResponse = func(error) string { return huge }
		if _, err := pub.Publish(t.Context(), refused); !errors.Is(err, ErrParentMissing) {
			t.Fatalf("refused export = %v", err)
		}
		saved := f.request("inv-saved", "out.txt", "content")
		saved.FormatResponse = func(Receipt) (string, error) { return huge, nil }
		if _, err := pub.Publish(t.Context(), saved); !errors.Is(err, errRecordOversize) {
			t.Fatalf("export with an oversize reply = %v", err)
		}
		f.outcomes.fail.Store(false)
		f.recoverSession(pub, allowRecovery)
		for _, inv := range []string{"inv-refused", "inv-saved"} {
			if outcome, found := f.outcome(inv); !found || outcome.Succeeded {
				t.Fatalf("recorder down=%t %s: found=%t %+v", recorderDown, inv, found, outcome)
			}
		}
		if _, there := f.saved("out.txt"); there {
			t.Fatal("an export that was refused is on disk")
		}
	}
}

// A failure that could be kept nowhere is reported as such to the caller, so
// that the next call for it is not a surprise.
func TestFailureThatCannotBeKeptIsReported(t *testing.T) {
	f := newExportFixture(t)
	f.outcomes.fail.Store(true)
	pub := f.publisher(4096)
	pub.reached = func(stage string) {
		if stage == "after_failed_outcome" {
			intents := filepath.Join(f.at.meta, intentsSubdir)
			testutil.FailErr(t, "remove the intents", os.RemoveAll(intents))
			testutil.FailErr(t, "block the intents", os.WriteFile(intents, nil, 0o600))
		}
	}
	_, err := pub.Publish(t.Context(), f.request("inv", "missing/out.txt", "content"))
	blocked := errors.Is(err, syscall.ENOTDIR) || errors.Is(err, fseffect.ErrSymlink)
	if !errors.Is(err, ErrParentMissing) || !blocked {
		t.Fatalf("err = %v, want the refusal and the write that kept it from being recorded", err)
	}
}

// A refusal by the tool is settled like any other failure, and never undoes an
// export that already happened.
func TestRefusalStandsUnlessTheResultWasSaved(t *testing.T) {
	f := newExportFixture(t)
	svc := &Service{Publisher: f.publisher(4096)}
	req := f.request("inv-refused", "refused.txt", "content")
	outcome, err := svc.Refuse(t.Context(), req, ErrInvalidFormat)
	testutil.FailErr(t, "refuse", err)
	if outcome.Succeeded || outcome.ErrorCode != ErrorCode(ErrInvalidFormat).String() || outcome.ResponseBody == "" {
		t.Fatalf("refused outcome = %+v", outcome)
	}
	if _, err := svc.Publish(t.Context(), req); !errors.Is(err, ErrRecordedExportFailed) {
		t.Fatalf("export after the refusal = %v", err)
	}
	req = f.request("inv-saved", "saved.txt", "content")
	_, err = svc.Publish(t.Context(), req)
	testutil.FailErr(t, "export", err)
	outcome, err = svc.Refuse(t.Context(), req, ErrWriteNotAuthorized)
	testutil.FailErr(t, "refuse after the export", err)
	if !outcome.Succeeded {
		t.Fatalf("a refusal undid a saved result: %+v", outcome)
	}
}
