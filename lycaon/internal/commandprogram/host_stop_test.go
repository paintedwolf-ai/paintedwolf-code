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
	status   int
	explicit bool
	jobs     *fakeJobs
}

func (d deniedLaunch) Fork(ctx context.Context) (Dispatch, func(), error) {
	child, release, err := d.Dispatch.Fork(ctx)
	return deniedLaunch{child, d.status, d.explicit, d.jobs}, release, err
}

func (d deniedLaunch) Invoke(ctx context.Context, req OperationRequest, streams Streams) (CallOutcome, error) {
	if args := req.Argv.Values(); len(args) == 1 && args[0] == "wait" {
		// The fixture holds background work until the foreground joins it.
		return Produced(d.jobs.runs[0](ctx, Streams{}))
	}
	return d.Dispatch.Invoke(ctx, req, streams)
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
	call := CallOutcome{Producer: toolcontract.ProducerResult{
		Status: d.status, Terminal: toolcontract.ProducerCompleted, Complete: true,
		PublicationEligible: d.status == 0, EffectCertainty: toolcontract.EffectAttempted,
		Evidence: toolcontract.OperationEvidence{EvidenceRef: "attempt"},
	}}
	if d.explicit {
		call.HostStop = policycode.ApprovalDenied
		return call, nil
	}
	return call, &codedError{policycode.ApprovalDenied}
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
			"wait":      "fail > out & wait",
		} {
			for _, explicit := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s-%d-explicit=%t", name, status, explicit), func(t *testing.T) {
					f := newEvalFixture(t)
					f.ports.Dispatch = deniedLaunch{f.ports.Dispatch, status, explicit, f.jobs}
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
}
