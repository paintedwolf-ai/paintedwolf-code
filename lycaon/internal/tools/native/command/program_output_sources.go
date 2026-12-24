package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func resolveOutputMappings(ctx context.Context, recorder *invocation.SQLRecorder, run *programRun, mappings []toolcontract.StreamSourceMapping, streamLen int64) *sourceMappingBuffer {
	out := newSourceMappingBuffer(ctx, run.memory)
	if len(mappings) == 0 || streamLen <= 0 {
		return out
	}
	outputDir := strings.TrimSpace(run.tc.Host.SessionOutputDir)
	appendCoalesced := func(m toolcontract.StreamSourceMapping) {
		if m.OutputStartByte < 0 {
			m.SourceStartByte += -m.OutputStartByte
			m.OutputStartByte = 0
		}
		if m.OutputEndByte > streamLen {
			m.SourceEndByte -= m.OutputEndByte - streamLen
			m.OutputEndByte = streamLen
		}
		if m.OutputEndByte <= m.OutputStartByte || m.SourceEndByte <= m.SourceStartByte {
			return
		}
		if m.OutputEndByte-m.OutputStartByte != m.SourceEndByte-m.SourceStartByte {
			return
		}
		out.Append(m)
	}
	for _, m := range mappings {
		if out.disabled {
			break
		}
		if prevProg, prevStream, ok := parseOutputSource(m.Source.SourceID, outputDir); ok && recorder != nil {
			prevRef := invocation.ProgramOutputReference(prevProg, prevStream)
			previous, err := recorder.ReadProgramOutputMappings(ctx, run.tc.Identity.SessionID, prevProg, prevRef, run.memory)
			if err == nil && len(previous.Mappings) > 0 && m.Source.EndByte == previous.Blob.Size && previous.Blob.MatchesContentDigest(m.Source.SHA256) {
				proj, projErr := commandprogram.ProjectStreamMappings(ctx, run.memory, previous.Mappings, m.SourceStartByte, m.SourceEndByte-m.SourceStartByte, commandprogram.MappingExactSlice)
				if projErr == nil && proj != nil {
					for _, pm := range proj.Mappings {
						pm.OutputStartByte += m.OutputStartByte
						pm.OutputEndByte += m.OutputStartByte
						if m.PrintedLine != 0 {
							pm.PrintedLine = m.PrintedLine
						}
						appendCoalesced(pm)
					}
					_ = proj.Close()
				}
			}
			if previous != nil {
				previous.Close()
			}
			continue
		}
		appendCoalesced(m)
	}
	return out
}

func parseOutputSource(sourceID, outputDir string) (programID, stream string, ok bool) {
	if !strings.HasPrefix(sourceID, "disk:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(sourceID, "disk:")
	trimmed := strings.TrimPrefix(rest, "/")
	var base string
	if strings.HasPrefix(trimmed, "@output/") {
		base = strings.TrimPrefix(trimmed, "@output/")
	} else if strings.HasPrefix(trimmed, "$output/") {
		base = strings.TrimPrefix(trimmed, "$output/")
	} else if outputDir != "" {
		cleanPath := filepath.Clean(rest)
		dir := filepath.Dir(cleanPath)
		wantDir := filepath.Clean(outputDir)
		canonDir := filepath.Clean(fspath.CanonicalPath(outputDir))
		if dir == wantDir || dir == canonDir {
			base = filepath.Base(cleanPath)
		}
	}
	if base == "" || strings.Contains(base, "/") || strings.Contains(base, string(filepath.Separator)) {
		return "", "", false
	}
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 {
		return "", "", false
	}
	prog, ext := base[:dot], base[dot+1:]
	if ext != "stdout" && ext != "stderr" {
		return "", "", false
	}
	return prog, ext, true
}

func (r *ProgramRuntime) commitStreamSourceDeliveries(ctx context.Context, run *programRun, programID, ref string, screenedBytes []byte, mappings []toolcontract.StreamSourceMapping, ranges [][2]int64, creditedRecords map[string]bool) {
	observer := r.SourceObserver
	responseID := run.parentReceipt
	if responseID == "" {
		responseID = programID
	}
	for _, rng := range ranges {
		winStart, winEnd := rng[0], rng[1]
		if winEnd <= winStart || winEnd-winStart > int64(len(screenedBytes)) {
			continue
		}
		proj, err := commandprogram.ProjectStreamMappings(ctx, run.memory, mappings, winStart, winEnd-winStart, commandprogram.MappingExactSlice)
		if err != nil || proj == nil {
			continue
		}
		for _, group := range groupNumberedDeliveries(withoutMessageRows(proj.Mappings)) {
			var lines []evidence.DeliveredLine
			for _, m := range group {
				streamStart, streamEnd := winStart+m.OutputStartByte, winStart+m.OutputEndByte
				if streamStart < winStart || streamEnd <= streamStart || streamEnd-winStart > int64(len(screenedBytes)) {
					lines = nil
					break
				}
				delivered := screenedBytes[streamStart-winStart : streamEnd-winStart]
				if !strings.HasPrefix(m.Source.SourceID, "record:") {
					tools.RememberCommandSourceDelivery(ctx, run.tc, run.memory, m, delivered)
				}
				local := m
				local.OutputStartByte, local.OutputEndByte = streamStart, streamEnd
				lines = append(lines, evidence.DeliveredLine{Mapping: local, Bytes: delivered})
			}
			if len(lines) == 0 || observer == nil || r.Recorder == nil {
				continue
			}
			if strings.HasPrefix(lines[0].Mapping.Source.SourceID, "record:") {
				commitRecordDelivery(ctx, r.Recorder, r.sessionResources(run.tc.Identity.SessionID), run, observer, programID, ref, responseID, lines, creditedRecords)
				continue
			}
			commitSourceDelivery(ctx, r.Recorder, r.sessionResources(run.tc.Identity.SessionID), run, observer, programID, ref, responseID, lines)
		}
		_ = proj.Close()
	}
}

func commitRecordDelivery(ctx context.Context, recorder *invocation.SQLRecorder, admission invocation.ProgramFeedbackAdmission, run *programRun, observer invocation.ProgramSourceObserver, programID, ref, responseID string, lines []evidence.DeliveredLine, credited map[string]bool) {
	first := lines[0].Mapping
	relName, identity, ok := evidence.ParseRecordSourcePin(first.Source.SourceID)
	if !ok {
		return
	}
	rel, ok := recordrelations.Lookup(relName)
	if !ok || rel.Evidence.Kind == "" || rel.Evidence.Kind == "none" {
		return
	}
	if credited[first.Source.SourceID] {
		return
	}
	merged, delivered, ok := joinRecordFragments(lines)
	if !ok {
		return
	}
	last := lines[len(lines)-1].Mapping
	deliveryID := fmt.Sprintf("%s:%d:%d", ref, first.OutputStartByte, last.OutputEndByte)
	obs, err := evidence.ConfirmDeliveredRecord(relName, identity, string(rel.Evidence.Kind), first.Source, delivered, merged, responseID, deliveryID)
	if err != nil {
		return
	}
	delivery := invocation.ProgramSourceDelivery{
		SessionID:       run.tc.Identity.SessionID,
		ProgramID:       programID,
		OutputReference: ref,
		Observation:     obs,
		OutputStartByte: first.OutputStartByte,
		OutputEndByte:   last.OutputEndByte,
	}
	settlement, commitErr := recorder.CommitProgramSourceDelivery(ctx, delivery, observer, admission)
	if commitErr == nil {
		credited[first.Source.SourceID] = true
		tagRecordDelivery(run, settlement.SourceOwnerReference, relName, identity)
	}
}

// joinRecordFragments joins the consecutive fragments of one delivered row.
func joinRecordFragments(lines []evidence.DeliveredLine) (toolcontract.StreamSourceMapping, []byte, bool) {
	merged := lines[0].Mapping
	merged.OutputStartByte = 0
	var delivered []byte
	for i, line := range lines {
		if line.Mapping.PrintedLine != 0 || line.Mapping.Source != merged.Source {
			return merged, nil, false
		}
		if i > 0 && (line.Mapping.SourceStartByte != merged.SourceEndByte || line.Mapping.OutputStartByte != lines[i-1].Mapping.OutputEndByte) {
			return merged, nil, false
		}
		delivered = append(delivered, line.Bytes...)
		merged.SourceEndByte = line.Mapping.SourceEndByte
	}
	merged.OutputEndByte = int64(len(delivered))
	return merged, delivered, true
}

// withoutMessageRows leaves the mappings that can earn evidence. A message row
// can cover the same bytes and would part the fragments of an evidence row.
func withoutMessageRows(mappings []toolcontract.StreamSourceMapping) []toolcontract.StreamSourceMapping {
	return slices.DeleteFunc(slices.Clone(mappings), func(m toolcontract.StreamSourceMapping) bool {
		_, _, ok := readRelationMessage(m.Source.SourceID)
		return ok
	})
}

func tagRecordDelivery(run *programRun, reference, relation, identity string) {
	handle := strings.TrimSpace(reference)
	if handle == "" {
		return
	}
	run.tc.Effects.Out.AddSourceDelivery(tools.SourceDeliveryTag{
		Handle:   handle,
		Coverage: hostmarker.FormatRecordCoverage(relation, identity),
	})
}

// groupNumberedDeliveries joins consecutive numbered lines of one source. Every other
// mapping stands alone.
func groupNumberedDeliveries(mappings []toolcontract.StreamSourceMapping) [][]toolcontract.StreamSourceMapping {
	var groups [][]toolcontract.StreamSourceMapping
	for _, m := range mappings {
		if n := len(groups); n > 0 {
			last := groups[n-1][len(groups[n-1])-1]
			if m.PrintedLine != 0 && last.PrintedLine+1 == m.PrintedLine && last.Source == m.Source && last.SourceEndByte == m.SourceStartByte {
				groups[n-1] = append(groups[n-1], m)
				continue
			}
			if m.PrintedLine == 0 && last.PrintedLine == 0 && strings.HasPrefix(m.Source.SourceID, "record:") && last.Source == m.Source && last.SourceEndByte == m.SourceStartByte && last.OutputEndByte == m.OutputStartByte {
				groups[n-1] = append(groups[n-1], m)
				continue
			}
		}
		groups = append(groups, []toolcontract.StreamSourceMapping{m})
	}
	return groups
}

// commitSourceDelivery records one delivered window as one observation.
func commitSourceDelivery(ctx context.Context, recorder *invocation.SQLRecorder, admission invocation.ProgramFeedbackAdmission, run *programRun, observer invocation.ProgramSourceObserver, programID, ref, responseID string, lines []evidence.DeliveredLine) {
	first, last := lines[0].Mapping, lines[len(lines)-1].Mapping
	var deliveredBytes int
	for _, line := range lines {
		deliveredBytes += len(line.Bytes)
	}
	relPath, captured, release, ok := loadCapturedSourceForPin(ctx, run, first.Source, deliveredBytes)
	if !ok {
		return
	}
	defer release()
	deliveryID := fmt.Sprintf("%s:%d:%d", ref, first.OutputStartByte, last.OutputEndByte)
	var obs evidence.DeliveredSourceObservation
	var err error
	if first.PrintedLine != 0 {
		obs, err = evidence.ConfirmDeliveredLines(relPath, first.Source, captured, lines, responseID, deliveryID)
	} else {
		local := first
		local.OutputStartByte, local.OutputEndByte = 0, int64(deliveredBytes)
		obs, err = evidence.ConfirmDeliveredSource(relPath, first.Source, captured, lines[0].Bytes, local, responseID, deliveryID)
	}
	if err != nil {
		return
	}
	delivery := invocation.ProgramSourceDelivery{SessionID: run.tc.Identity.SessionID, ProgramID: programID, OutputReference: ref, Observation: obs,
		OutputStartByte: first.OutputStartByte, OutputEndByte: last.OutputEndByte}
	if first.PrintedLine != 0 {
		for _, line := range lines {
			delivery.NumberedLines = append(delivery.NumberedLines, line.Mapping)
		}
	}
	settlement, commitErr := recorder.CommitProgramSourceDelivery(ctx, delivery, observer, admission)
	if commitErr == nil {
		tagDelivery(run, settlement.SourceOwnerReference, relPath, obs)
		recordDeliveredRead(run, first.Source, obs)
	}
}

// tagDelivery prints a delivery's handle and coverage on the call's result.
func tagDelivery(run *programRun, reference, path string, obs evidence.DeliveredSourceObservation) {
	handle := strings.TrimSpace(reference)
	if handle == "" {
		return
	}
	fact := obs.Record().SourceDelivery
	run.tc.Effects.Out.AddSourceDelivery(tools.SourceDeliveryTag{
		Handle: handle, Coverage: hostmarker.FormatEvidenceCoverage(path, fact.StartLine, fact.EndLine),
	})
}

// commitProgramWindows records the windows operations returned, from their own results.
// A window counts only when its rows reached the delivered output as encoded: one
// screened or cut from the preview was not delivered and stays uncited.
func commitProgramWindows(ctx context.Context, observer invocation.ProgramSourceObserver, run *programRun, programID, ref string, parts []deliveredOutputPart) {
	windows := run.windows.Take()
	if observer == nil || len(windows) == 0 {
		return
	}
	responseID := run.parentReceipt
	if responseID == "" {
		responseID = programID
	}
	for i, window := range windows {
		encoded, err := literaljson.Marshal(window.Body)
		if err != nil || !outputRangesContain(parts, encoded) {
			continue
		}
		obs, err := evidence.ConfirmNumberedWindow(window.Path, window.Body, responseID, fmt.Sprintf("%s:window:%d", ref, i))
		if err != nil {
			continue
		}
		reference, err := observer.CommitDeliveredSource(ctx, run.tc.Identity.SessionID, obs)
		if err == nil {
			tagDelivery(run, reference, window.Path, obs)
			tools.RememberCommandDocumentWindow(ctx, run.tc, window)
		}
	}
}

func outputRangesContain(parts []deliveredOutputPart, encoded []byte) bool {
	for _, part := range parts {
		if bytes.Contains(part.data, encoded) {
			return true
		}
	}
	return false
}

// Capturing source for optional read credit never makes a successful output fail.
// Admission covers the raw buffer, decoder expansion/copies, and delivered lines.
func loadCapturedSourceForPin(ctx context.Context, run *programRun, pin toolcontract.SourcePin, deliveredBytes int) (string, []byte, func(), bool) {
	if !strings.HasPrefix(pin.SourceID, "disk:") || deliveredBytes < 1 || int64(deliveredBytes) > (math.MaxInt64-(64<<10))/32 || run.memory == nil {
		return "", nil, nil, false
	}
	location, ok := run.tc.ResolveSourceCapture(pin.SourceID)
	if !ok {
		return "", nil, nil, false
	}
	file, err := fseffect.OpenRead(location.Disk)
	if err != nil {
		return "", nil, nil, false
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	overhead := int64(deliveredBytes)*32 + (64 << 10)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > (math.MaxInt64-overhead)/8-1 {
		return "", nil, nil, false
	}
	size := info.Size()
	release, err := run.memory.Reserve(ctx, 8*(size+1)+overhead)
	if err != nil {
		return "", nil, nil, false
	}
	keep := false
	defer func() {
		if !keep {
			release()
		}
	}()
	raw := make([]byte, size+1)
	n, err := io.ReadFull(io.LimitReader(file, size+1), raw)
	if int64(n) != size || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
		return "", nil, nil, false
	}
	raw = raw[:n]
	if pin.Representation == toolcontract.OriginalEncodedBytes {
		keep = true
		return location.DisplayPath, raw, release, true
	}
	text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(max(size, 1)))
	if err != nil {
		return "", nil, nil, false
	}
	keep = true
	return location.DisplayPath, []byte(text), release, true
}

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
		emitted = append(emitted, out.RecordDeliveries.Emitted...)
		existing = append(existing, out.RecordDeliveries.Uncredited...)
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
