package command

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/tools"
)

// TrackSources follows the origin of what a tool outside a program reads and
// writes, by the same rules as one operation of a program. The returned
// function ends the call and records the origins.
func (r *ProgramRuntime) TrackSources(ctx context.Context, tool string, tc tools.ToolContext) (context.Context, func() error) {
	if r == nil || r.Provenance == nil {
		return ctx, func() error { return nil }
	}
	run := &programRun{tc: tc, custody: r.Provenance}
	tracker := run.beginOpTracker()
	return run.observeSources(ctx, tracker), func() error {
		run.finishOpTracker(ctx, tracker, outputStreamClass{topLevel: true}, true, outputStreamClass{}, false)
		prov, err := r.programHTTPProvenance(ctx, run, true)
		if err != nil {
			return fmt.Errorf("read the origins of what %s used: %w", tool, err)
		}
		if len(prov.ObservedURLs) == 0 && len(prov.Origins) == 0 {
			return nil
		}
		prov.Tool = tool
		_, err = r.Provenance.CommitProgramHTTPProvenance(context.WithoutCancel(ctx), evidence.ProgramProvenanceTarget{
			SessionID: tc.Identity.SessionID, ChatSessionID: tc.ChatSessionID(), ProjectDir: run.projectDir(),
		}, prov)
		if err != nil {
			return fmt.Errorf("record the origins of what %s wrote: %w", tool, err)
		}
		return nil
	}
}
