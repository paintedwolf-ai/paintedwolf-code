package command

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// pipeStageDisposition records per-source projection and sink facts observed on
// a single pipe edge. Unproven causes are omitted rather than inferred from
// command names or stage-wide byte counters.
type pipeStageDisposition struct {
	nextPipe   any
	projected  map[string]bool
	redirected bool
	topLevel   bool
}

func recordSinkForClass(cls outputStreamClass) tools.RecordSink {
	switch {
	case cls.topLevel:
		return tools.RecordSinkStdout
	case cls.redirectPath != "":
		return tools.RecordSinkRedirected
	case cls.piped:
		return tools.RecordSinkPiped
	default:
		return tools.RecordSinkUnknown
	}
}

func reasonForEmittedRecordPin(pin tools.EmittedRecordPin, inFinal map[string]bool, edges map[any]pipeStageDisposition) string {
	if inFinal[pin.SourceID] {
		return "cut"
	}
	switch pin.Sink {
	case tools.RecordSinkStdout, tools.RecordSinkRedirected:
		return "cut"
	case tools.RecordSinkPiped:
		return reasonForPipedRecordPin(pin.SourceID, pin.Pipe, edges)
	default:
		return ""
	}
}

func reasonForPipedRecordPin(sourceID string, startPipe any, edges map[any]pipeStageDisposition) string {
	if startPipe == nil || len(edges) == 0 {
		return ""
	}
	visited := map[any]bool{}
	pipe := startPipe
	for pipe != nil && !visited[pipe] {
		visited[pipe] = true
		edge, ok := edges[pipe]
		if !ok {
			return ""
		}
		switch {
		case edge.projected[sourceID]:
			if edge.redirected || edge.topLevel {
				return "cut"
			}
			pipe = edge.nextPipe
		case edge.redirected:
			return "cut"
		default:
			// Without per-source projection or redirection facts from the
			// consumer, the cause cannot be proven for this specific record,
			// so omit it.
			return ""
		}
	}
	return ""
}

func settleRecordProvenance(run *programRun, finalMappings []toolcontract.StreamSourceMapping, creditedRecords map[string]bool) {
	if run == nil || run.tc.Effects.Out == nil {
		return
	}
	sessionID := run.tc.Identity.SessionID
	programID := run.root.Identity.ProgramID
	turn := run.tc.Identity.UserTurn
	edges := run.snapshotPipeEdges()
	inFinal := map[string]bool{}
	for _, m := range finalMappings {
		if strings.HasPrefix(m.Source.SourceID, "record:") {
			inFinal[m.Source.SourceID] = true
		}
	}
	var emitted []tools.EmittedRecordPin
	var existing []tools.UncreditedRecordRead
	run.tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		emitted = append(emitted, out.EmittedRecordPins...)
		existing = append(existing, out.UncreditedRecordReads...)
	})
	for sourceID := range creditedRecords {
		if relName, id, ok := evidence.ParseRecordSourcePin(sourceID); ok {
			evidence.RecordCreditedRecord(sessionID, relName, id)
		}
	}
	seenUncredited := map[string]bool{}
	cutPinRelations := map[string]bool{}
	for _, pin := range emitted {
		if creditedRecords[pin.SourceID] {
			continue
		}
		reason := reasonForEmittedRecordPin(pin, inFinal, edges)
		if reason == "" {
			continue
		}
		seenUncredited[pin.SourceID] = true
		if reason == "cut" {
			cutPinRelations[pin.Relation] = true
		}
		read := tools.UncreditedRecordRead{
			Relation:     pin.Relation,
			EvidenceKind: pin.EvidenceKind,
			Reason:       reason,
			RecordID:     pin.RecordID,
			DirectQuery:  pin.DirectQuery,
			RootID:       pin.RootID,
		}
		run.tc.Effects.Out.AddUncreditedRecordRead(read)
		evidence.RecordUncreditedRecord(sessionID, evidence.UncreditedRecordEntry{
			Relation:     read.Relation,
			EvidenceKind: read.EvidenceKind,
			Reason:       read.Reason,
			RecordID:     read.RecordID,
			DirectQuery:  read.DirectQuery,
			RootID:       read.RootID,
			ProgramID:    programID,
			Turn:         turn,
		})
	}
	for _, u := range existing {
		if u.RecordID == "" && u.Reason == "cut" && cutPinRelations[u.Relation] {
			continue
		}
		evidence.RecordUncreditedRecord(sessionID, evidence.UncreditedRecordEntry{
			Relation:     u.Relation,
			EvidenceKind: u.EvidenceKind,
			Reason:       u.Reason,
			RecordID:     u.RecordID,
			DirectQuery:  u.DirectQuery,
			RootID:       u.RootID,
			ProgramID:    programID,
			Turn:         turn,
		})
	}
	for _, m := range finalMappings {
		if creditedRecords[m.Source.SourceID] || seenUncredited[m.Source.SourceID] {
			continue
		}
		relName, id, ok := evidence.ParseRecordSourcePin(m.Source.SourceID)
		if !ok {
			continue
		}
		rel, ok := recordrelations.Lookup(relName)
		if !ok || rel.Evidence.Kind == "" || rel.Evidence.Kind == "none" {
			continue
		}
		seenUncredited[m.Source.SourceID] = true
		read := tools.UncreditedRecordRead{
			Relation:     relName,
			EvidenceKind: string(rel.Evidence.Kind),
			Reason:       "cut",
			RecordID:     id,
		}
		run.tc.Effects.Out.AddUncreditedRecordRead(read)
		evidence.RecordUncreditedRecord(sessionID, evidence.UncreditedRecordEntry{
			Relation:     read.Relation,
			EvidenceKind: read.EvidenceKind,
			Reason:       read.Reason,
			RecordID:     read.RecordID,
			DirectQuery:  read.DirectQuery,
			RootID:       read.RootID,
			ProgramID:    programID,
			Turn:         turn,
		})
	}
}
