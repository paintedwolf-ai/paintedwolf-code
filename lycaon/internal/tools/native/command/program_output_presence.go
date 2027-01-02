package command

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordDeliveredRead states a committed delivery as text the model received:
// its lines show as read in the editor when an attached folder holds the file, and
// the file joins the result's source context. Lines a later stage or the output
// window dropped were never delivered, so they are never stated.
func recordDeliveredRead(run *programRun, pin toolcontract.SourcePin, obs evidence.DeliveredSourceObservation) {
	location, ok := run.tc.ResolveSourceCapture(pin.SourceID)
	fact := obs.Record().SourceDelivery
	if !ok || fact.StartLine < 1 || fact.EndLine < fact.StartLine {
		return
	}
	recordPath := func() {
		run.tc.RecordSourcePath(filepath.Join(location.Disk.Root, location.Disk.Rel), api.NavigationEntryKindFile)
	}
	if location.RootID == "" {
		run.tc.Effects.Out.WithLock(func(*tools.ToolInvocationOut) { recordPath() })
		return
	}
	target := agentpresence.Target{RootID: location.RootID, Path: location.Path, BranchID: string(run.tc.ProjectBranch(location.RootID))}
	span := agentpresence.Span{StartLine: fact.StartLine, EndLine: fact.EndLine}
	run.tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		appendDeliveredSpan(out, target, span)
		recordPath()
	})
}

// appendDeliveredSpan keeps one read per file, however many windows of it a
// program delivered.
func appendDeliveredSpan(out *tools.ToolInvocationOut, target agentpresence.Target, span agentpresence.Span) {
	for i := range out.SourceReads {
		read := &out.SourceReads[i]
		if read.Target == target && read.Extent == api.AgentPresenceExtentRange && read.Document == (agentpresence.Document{}) && len(read.ItemSpans) == 0 {
			read.Spans = append(read.Spans, span)
			return
		}
	}
	out.SourceReads = append(out.SourceReads, agentpresence.Read{Target: target, Extent: api.AgentPresenceExtentRange, Spans: []agentpresence.Span{span}})
}
