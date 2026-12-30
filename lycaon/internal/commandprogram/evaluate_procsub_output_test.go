package commandprogram

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// relayLaunch models a child that succeeds independently of stream delivery.
type relayLaunch struct {
	Dispatch
	failure error
}

func (l relayLaunch) Launch(_ context.Context, request OperationRequest, _ Streams) (CallOutcome, error) {
	writer, ok := request.Argv[len(request.Argv)-1].ProcessSubstitution().OpenWriter()
	if !ok {
		return Produced(toolcontract.ProducerResult{}, errors.New("missing substitution output"))
	}
	_, err := io.WriteString(writer, "prefix\n")
	if err == nil && l.failure == nil {
		_, err = io.WriteString(writer, "suffix\n")
	}
	if err == nil {
		err = l.failure
	}
	return Produced(completed(0), writer.CloseWithError(err))
}

func TestProcessSubstitutionOutputPublication(t *testing.T) {
	t.Run("failed delivery abandons staged file", func(t *testing.T) {
		f := newEvalFixture(t)
		cause := errors.New("relay interrupted")
		f.ports.Dispatch = relayLaunch{Dispatch: f.ports.Dispatch, failure: cause}
		out, err := f.run(t, t.Context(), "external -- fixture >(cat > captured)")
		if len(f.publication.published) != 0 || !slices.Contains(f.publication.abandoned, "captured") {
			t.Fatalf("published %v abandoned %v outcome %+v err %v", f.publication.published, f.publication.abandoned, out, err)
		}
		for _, child := range out.Children {
			if child.Command == "cat" && errors.Is(child.Diagnostic, cause) && !child.Result.PublicationEligible {
				return
			}
		}
		t.Fatalf("consumer lost relay failure: %+v err %v", out, err)
	})
	t.Run("intentional early stop publishes prefix", func(t *testing.T) {
		f := newEvalFixture(t)
		f.ports.Dispatch = relayLaunch{Dispatch: f.ports.Dispatch}
		out, err := f.run(t, t.Context(), "external -- fixture >(head -n 1 > captured)")
		if err != nil || out.Status != 0 || f.publication.published["captured"] != "prefix\n" {
			t.Fatalf("published %v outcome %+v err %v", f.publication.published, out, err)
		}
	})
}
