package commandprogram

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type deniedLaunch struct {
	Dispatch
	status int
}

func (d deniedLaunch) Fork(ctx context.Context) (Dispatch, func(), error) {
	child, release, err := d.Dispatch.Fork(ctx)
	return deniedLaunch{child, d.status}, release, err
}

func (d deniedLaunch) Launch(ctx context.Context, req OperationRequest, streams Streams) (CallOutcome, error) {
	if req.StreamPreparation != nil {
		prepared, err := req.StreamPreparation.PrepareStreams(ctx)
		if err != nil {
			return Produced(ownerResult(err), err)
		}
		streams = prepared
	}
	if _, err := io.WriteString(streams.Output, "replacement\n"); err != nil {
		return Produced(ownerResult(err), err)
	}
	return CallOutcome{Producer: toolcontract.ProducerResult{
		Status: d.status, Terminal: toolcontract.ProducerCompleted, Complete: true,
		PublicationEligible: d.status == 0, EffectCertainty: toolcontract.EffectAttempted,
		Evidence: toolcontract.OperationEvidence{EvidenceRef: "attempt"},
	}}, &codedError{policycode.ApprovalDenied}
}

func TestHostDenialStopsPublicationAndAdmission(t *testing.T) {
	for _, status := range []int{0, 7} {
		for name, body := range map[string]string{
			"overwrite": "fail > out",
			"append":    "fail >> out",
			"first":     "fail | cat > out",
			"middle":    "echo input | fail | cat > out",
			"last":      "echo input | fail > out",
			"group":     "{ fail; } > out",
			"subshell":  "(fail) > out",
			"and":       "fail && echo yes > out",
			"or":        "fail > out || true",
			"negation":  "! fail > out",
			"expansion": "echo $(fail) > out",
			"stream":    "cat <(fail) > out",
		} {
			t.Run(fmt.Sprintf("%s-%d", name, status), func(t *testing.T) {
				f := newEvalFixture(t)
				f.ports.Dispatch = deniedLaunch{f.ports.Dispatch, status}
				f.publication.published = map[string]string{"out": "original"}
				out, err := f.run(t, t.Context(), "set +e; echo early > prior; "+body+"; echo later > after; exit 0")
				files := f.publication.published
				if out.Stop == nil || out.Stop.Result.StopCode != policycode.ApprovalDenied || files["out"] != "original" || files["prior"] != "early\n" || len(files) != 2 {
					t.Fatalf("host stop=%+v files=%q calls=%q err=%v", out.Stop, files, f.log.argv(), err)
				}
				for _, child := range out.Children {
					r := child.Result
					if r.Evidence.EvidenceRef == "attempt" && r.Status == status && r.Terminal == toolcontract.ProducerCompleted && r.EffectCertainty == toolcontract.EffectAttempted {
						return
					}
				}
				t.Fatalf("lost the actual command result: %+v", out.Children)
			})
		}
	}
}
