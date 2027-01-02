package mutation

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
)

func TestRedirectExactStreamValidatesLengthAndPinnedBase(t *testing.T) {
	for _, size := range []string{"small", "large"} {
		payload := "suffix\n"
		if size == "large" {
			payload = strings.Repeat(payload, 800000)
		}
		for _, action := range []string{"replace", "append", "under", "over", "changed during review"} {
			t.Run(size+"/"+action, func(t *testing.T) {
				h := newHarness(t, map[string]string{"out": "original\n"})
				target, err := h.owners.captureDestination(t.Context(), h.tc, h.invocation().Identity.ExecutionID, h.path("out"), "out")
				testutil.FailErr(t, "pin destination", err)
				input := native.WriteInput{Path: target.abs, Exact: true, Source: strings.NewReader(payload), SourceBytes: int64(len(payload)),
					Admission: native.WriteExecutionPinned, Destination: target.pin, Append: action == "append"}
				if action == "under" {
					input.SourceBytes--
				}
				if action == "over" {
					input.SourceBytes++
				}
				if action == "changed during review" {
					h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
						return os.WriteFile(h.path("out"), []byte("human\n"), 0o644)
					}
				}
				result, err := h.owners.Operations.Write.Apply(t.Context(), input, h.tc)
				if action == "replace" || action == "append" {
					testutil.FailErr(t, "publish exact stream", err)
					want := payload
					if input.Append {
						want = "original\n" + payload
					}
					if h.read("out") != want || !result.Saved || result.PublishedSHA256 == "" || result.ResultBytes != len(want) {
						t.Fatalf("stream settlement %+v", result)
					}
				} else {
					if err == nil {
						t.Fatal("invalid stream or changed pin published")
					}
					want := "original\n"
					if action == "changed during review" {
						want = "human\n"
					}
					if h.read("out") != want {
						t.Fatal("refused stream replaced destination")
					}
				}
			})
		}
	}

}

type countingStreamReader struct {
	r     io.Reader
	reads int
}

func (c *countingStreamReader) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

func TestExactWriteRejectsAmbiguousOrUnboundedStreamBeforeEffects(t *testing.T) {
	h := newHarness(t, map[string]string{"out": "original\n"})
	for _, input := range []native.WriteInput{
		{Exact: true, Source: strings.NewReader("x"), Bytes: []byte{}},
		{Exact: true, Source: strings.NewReader("x"), SourceBytes: -1},
		{Exact: true, Source: strings.NewReader("x"), SourceBytes: math.MaxInt64},
		{Exact: true, SourceBytes: 1},
		{Source: strings.NewReader("x"), SourceBytes: 1},
	} {
		var counter *countingStreamReader
		if input.Source != nil {
			counter = &countingStreamReader{r: input.Source}
			input.Source = counter
		}
		reviewCalls := 0
		tc := h.tc
		tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
			reviewCalls++
			return nil
		}
		input.Path, input.Admission = h.path("out"), native.WriteExecutionPinned
		result, err := h.owners.Operations.Write.Apply(t.Context(), input, tc)
		if err == nil {
			t.Fatal("invalid exact input admitted")
		}
		if result.Saved || result.PublishedSHA256 != "" {
			t.Fatalf("refused exact write reported saved result: %+v", result)
		}
		if counter != nil && counter.reads != 0 {
			t.Fatalf("refused exact write read %d times from stream before rejecting", counter.reads)
		}
		if reviewCalls != 0 {
			t.Fatalf("refused exact write triggered %d file change reviews", reviewCalls)
		}
		if h.read("out") != "original\n" {
			t.Fatal("invalid input changed destination")
		}
	}
}

type failingStageSettlement struct {
	sourceeffect.Journal
}

type failingStagePending struct{}

func (failingStageSettlement) PrepareEffect(context.Context, sourceeffect.Plan) (sourceeffect.Pending, error) {
	return failingStagePending{}, nil
}

func (failingStagePending) ID() string { return "pending-stage-1" }

func (failingStagePending) Finish(context.Context, *fseffect.PublicationState, error) error {
	return errors.New("post-replace sync failure")
}

func TestFileStagePublishPreservesLandedResultOnError(t *testing.T) {
	h := newHarness(t, map[string]string{"out": "old\n"})
	h.tc.Identity.ProjectID = "proj-1"
	h.tc.Source.SourceMutations = failingStageSettlement{}
	target, err := h.owners.captureDestination(t.Context(), h.tc, h.invocation().Identity.ExecutionID, h.path("out"), "out")
	testutil.FailErr(t, "pin destination", err)

	spool, err := scratch.NewByteSpool()
	testutil.FailErr(t, "new byte spool", err)
	var admittedPublished commandprogram.OutputPublished
	stage := &fileStage{
		owners:       h.owners,
		target:       target,
		operator:     ">",
		spool:        spool,
		ctx:          t.Context(),
		maximum:      16 << 20,
		room:         tooloutput.NewSpillRoom(t.Context(), h.owners.Admission),
		releaseState: func() {},
		admission: tools.CommandOutputWrite{
			Publish: func(ctx context.Context, apply func(context.Context, tools.ToolContext) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error) {
				var applyErr error
				admittedPublished, applyErr = apply(ctx, h.tc)
				return admittedPublished, applyErr
			},
		},
	}
	payload := strings.Repeat("x", readcaps.MaxMutationBytes+1)
	_, err = stage.Write([]byte(payload))
	testutil.FailErr(t, "stage bytes", err)

	published, err := stage.Publish(t.Context())
	if err == nil {
		t.Fatal("expected post-replace settlement error")
	}
	wantSHA := textfile.SHA256([]byte(payload))
	if h.read("out") != payload {
		t.Fatalf("staged bytes did not land on disk")
	}
	if admittedPublished.PublishedRevision != wantSHA {
		t.Fatalf("admission callback lost landed revision: got %q want %q", admittedPublished.PublishedRevision, wantSHA)
	}
	if published.PublishedRevision != wantSHA {
		t.Fatalf("fileStage.Publish lost landed revision on error: got %q want %q", published.PublishedRevision, wantSHA)
	}
}
