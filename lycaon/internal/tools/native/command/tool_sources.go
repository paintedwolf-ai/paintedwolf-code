package command

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/tools"
)

// TrackSources follows the origin of what a tool outside a program reads and
// writes, by the same rules as one step of a program. The returned function
// ends the call: it states the outside sources of the reply and records those
// of every file the call wrote.
func (r *ProgramRuntime) TrackSources(ctx context.Context, tool string, tc tools.ToolContext) (context.Context, func() error) {
	if r == nil || r.Provenance == nil {
		return ctx, func() error { return nil }
	}
	run := &programRun{tc: tc, custody: r.Provenance}
	tracker := run.beginOpTracker()
	observed := evidence.WithContentFlowObserver(ctx, func(flow evidence.ContentFlow) { run.observeContentFlow(ctx, tracker, flow) })
	observed = evidence.WithExchangeProvenanceObserver(observed, tracker.addExchange)
	return observed, func() error {
		run.finishOpTracker(ctx, tracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)
		prov, err := run.programHTTPProvenance(ctx, r.Provenance, true)
		if err != nil {
			return fmt.Errorf("read the origin of what the call used: %w", err)
		}
		if urls := run.externalOutputURLs(); len(urls) > 0 && tc.Effects.Out != nil {
			tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) { out.RetrievedFrom = strings.Join(urls, ", ") })
		}
		if len(prov.CustodyPaths) == 0 {
			return nil
		}
		// The reply's own record belongs to the tool result; this one is the files'.
		prov.UntrustedContent, prov.SourceTool = false, tool
		_, err = r.Provenance.CommitProgramHTTPProvenance(context.WithoutCancel(ctx), evidence.ProgramProvenanceTarget{
			SessionID: tc.Identity.SessionID, ChatSessionID: tc.ChatSessionID(), ProjectDir: run.projectDir(),
		}, prov)
		if err != nil {
			return fmt.Errorf("record the origin of what the call wrote: %w", err)
		}
		return nil
	}
}
