package native

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
)

type failingStreamSettlement struct {
	sourceeffect.Journal
}

type failingStreamPending struct{}

func (failingStreamSettlement) PrepareEffect(context.Context, sourceeffect.Plan) (sourceeffect.Pending, error) {
	return failingStreamPending{}, nil
}

func (failingStreamPending) ID() string { return "pending-stream-1" }

func (failingStreamPending) Finish(context.Context, *fseffect.PublicationState, error) error {
	return errors.New("post-replace sync failure")
}

func TestApplyPinnedStreamPreservesCommittedResultOnSettlementFailure(t *testing.T) {
	for _, appendMode := range []bool{false, true} {
		name := "replace"
		if appendMode {
			name = "append"
		}
		t.Run(name, func(t *testing.T) {
			f := newPinnedDiskFixture(t, map[string]string{"out.bin": "old\n"})
			f.tctx.Identity.ProjectID = "proj-1"
			f.tctx.Source.SourceMutations = failingStreamSettlement{}
			dest, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "out.bin")
			testutil.FailErr(t, "capture destination", err)

			payload := strings.Repeat("x", readcaps.MaxMutationBytes+1)
			result, err := f.write.Apply(t.Context(), WriteInput{
				Path:        "out.bin",
				Exact:       true,
				Append:      appendMode,
				Source:      strings.NewReader(payload),
				SourceBytes: int64(len(payload)),
				Admission:   WriteExecutionPinned,
				Destination: dest,
			}, f.tctx)
			if err == nil {
				t.Fatal("expected post-replace settlement error")
			}
			wantDisk := payload
			if appendMode {
				wantDisk = "old\n" + payload
			}
			if gotDisk := f.disk(t, "out.bin"); gotDisk != wantDisk {
				t.Fatalf("disk = %q, want %q", gotDisk, wantDisk)
			}
			wantSHA := textfile.SHA256([]byte(wantDisk))
			if !result.Saved || !result.Accepted || result.PublishedSHA256 != wantSHA || result.ResultBytes != len(wantDisk) {
				t.Fatalf("committed write result lost on post-replace error: %+v (want saved=true sha=%s bytes=%d)", result, wantSHA, len(wantDisk))
			}
		})
	}
}
