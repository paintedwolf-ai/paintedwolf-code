package scratchexport

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

const testSession = "sess-export"

func allowWrite(context.Context, scratch.Destination) error { return nil }

func allowRecovery(context.Context, string, scratch.Destination) error { return nil }

func denyRecovery(context.Context, string, scratch.Destination) error { return ErrWriteNotAuthorized }

func denyWrite(context.Context, scratch.Destination) error { return ErrWriteNotAuthorized }

// exportFixture is one session's scratch folder with its private records.
type exportFixture struct {
	t        *testing.T
	at       exportFolders
	outcomes *faultyFileOutcomes
	produced atomic.Int32
}

func newExportFixture(t *testing.T) *exportFixture {
	t.Helper()
	at := exportFolders{scratch: t.TempDir(), meta: t.TempDir()}
	return &exportFixture{t: t, at: at, outcomes: &faultyFileOutcomes{FileOutcomes: FileOutcomes{
		// Like the session store, the resolver answers nobody who has stopped.
		MetaRoot: func(ctx context.Context, _ string) (string, error) { return at.meta, ctx.Err() },
	}}}
}

func (f *exportFixture) publisher(limit int64) *Publisher {
	return &Publisher{Quota: NewSessionQuota(limit), Outcomes: f.outcomes}
}

func (f *exportFixture) request(invocation, dest, payload string) ServiceRequest {
	return ServiceRequest{
		SessionID:      testSession,
		InvocationID:   invocation,
		ScratchRoot:    f.at.scratch,
		HostMetaRoot:   f.at.meta,
		Destination:    dest,
		Origin:         OriginInput{Custody: CustodyExternal, SourceURLs: []string{"https://example.test/" + invocation}, ExactMappingValid: true},
		AuthorizeWrite: allowWrite,
		Frame: func(limit int64) (FramedPayload, error) {
			f.produced.Add(1)
			return FrameText([]byte(payload), limit, false, nil)
		},
		FormatResponse: func(receipt Receipt) (string, error) {
			return FormatSavedEnvelope(receipt, map[string]any{"call": invocation})
		},
		FallbackResponse: func(cause error) string {
			return AttachExportFailure(`{"call":"`+invocation+`"}`, dest, cause)
		},
	}
}

// publishUntilCrash runs one export whose host stops at stage.
func (f *exportFixture) publishUntilCrash(pub *Publisher, req ServiceRequest, stage string) {
	f.t.Helper()
	crash := errors.New("host stopped at " + stage)
	before := pub.reached
	pub.reached = func(at string) {
		if at == stage {
			panic(crash)
		}
	}
	defer func() {
		pub.reached = before
		if got := recover(); got != crash { //nolint:errorlint // the very value this helper panics with
			f.t.Fatalf("export did not reach %s: %v", stage, got)
		}
	}()
	_, _ = pub.Publish(f.t.Context(), req)
}

func (f *exportFixture) recoverSession(pub *Publisher, authorize RecoveryAuthorizer) {
	f.t.Helper()
	testutil.FailErr(f.t, "recover", pub.Recover(f.t.Context(), f.at.meta, f.at.scratch, testSession, authorize))
}

func (f *exportFixture) outcome(invocation string) (ExportOutcome, bool) {
	f.t.Helper()
	outcome, found, err := f.outcomes.LookupExportOutcome(f.t.Context(), testSession, invocation)
	testutil.FailErr(f.t, "look up outcome", err)
	return outcome, found
}

func (f *exportFixture) inspect(dest string) CustodyAssessment {
	f.t.Helper()
	assessment, err := ProvenanceStore{}.Inspect(f.at.meta, f.at.scratch, testSession, dest)
	testutil.FailErr(f.t, "inspect "+dest, err)
	return assessment
}

// saved returns the content at dest, or false when nothing is there.
func (f *exportFixture) saved(dest string) (string, bool) {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.at.scratch, dest))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	testutil.FailErr(f.t, "read "+dest, err)
	return string(raw), true
}

func (f *exportFixture) put(dest, content string) {
	f.t.Helper()
	testutil.FailErr(f.t, "write "+dest, os.WriteFile(filepath.Join(f.at.scratch, dest), []byte(content), 0o600))
}

// editKeepingSizeAndTimes changes the bytes at dest and nothing a listing shows.
func (f *exportFixture) editKeepingSizeAndTimes(dest string) {
	f.t.Helper()
	path := filepath.Join(f.at.scratch, dest)
	info, err := os.Stat(path)
	testutil.FailErr(f.t, "stat "+dest, err)
	content, _ := f.saved(dest)
	edited := []byte(content)
	slices.Reverse(edited)
	f.put(dest, string(edited))
	testutil.FailErr(f.t, "restore times of "+dest, os.Chtimes(path, info.ModTime(), info.ModTime()))
}

func (f *exportFixture) entries(dir string) []string {
	f.t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	testutil.FailErr(f.t, "list "+dir, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (f *exportFixture) staged() []string {
	return f.entries(filepath.Join(f.at.scratch, filepath.FromSlash(stageSubdir)))
}

func (f *exportFixture) intents() []string {
	return f.entries(filepath.Join(f.at.meta, intentsSubdir))
}

// faultyFileOutcomes is the write-once outcome file store with a switchable
// persistence fault.
type faultyFileOutcomes struct {
	FileOutcomes
	fail atomic.Bool
}

func (s *faultyFileOutcomes) RecordExportOutcome(ctx context.Context, sessionID, invocationID string, outcome ExportOutcome) error {
	if s.fail.Load() {
		return errors.New("outcome store unavailable")
	}
	return s.FileOutcomes.RecordExportOutcome(ctx, sessionID, invocationID, outcome)
}
