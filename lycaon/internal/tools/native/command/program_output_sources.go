package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command/messagereads"
	"github.com/lycaon/lycaon/internal/tools/native/command/outputwindow"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func resolveOutputMappings(ctx context.Context, recorder *invocation.SQLRecorder, run *programRun, mappings []toolcontract.StreamSourceMapping, streamLen int64) *commandprogram.MappingBuffer {
	out := commandprogram.NewMappingBuffer(ctx, run.memory)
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
		if out.Closed() {
			break
		}
		// Saved output stands for the sources it repeats. Where none is known, its
		// lines are its own.
		repeats := false
		if prevProg, prevStream, ok := parseOutputSource(m.Source.SourceID, outputDir); ok && recorder != nil {
			prevRef := invocation.ProgramOutputReference(prevProg, prevStream)
			previous, err := recorder.ReadProgramOutputMappings(ctx, run.tc.Identity.SessionID, prevProg, prevRef, run.memory)
			if err == nil && len(previous.Mappings) > 0 && m.Source.EndByte == previous.Blob.Size && previous.Blob.MatchesContentDigest(m.Source.SHA256) {
				proj, projErr := commandprogram.ProjectStreamMappings(ctx, run.memory, previous.Mappings, m.SourceStartByte, m.SourceEndByte-m.SourceStartByte, commandprogram.MappingExactSlice)
				if projErr == nil && proj != nil {
					repeats = len(proj.Mappings) > 0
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
		}
		if !repeats {
			appendCoalesced(m)
		}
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

// commitStreamSourceDeliveries records what the delivered parts of one stream
// show of their sources.
func (r *ProgramRuntime) commitStreamSourceDeliveries(ctx context.Context, run *programRun, programID, ref string, parts []outputwindow.Part, mappings []toolcontract.StreamSourceMapping, creditedRecords map[string]bool) {
	responseID := run.parentReceipt
	if responseID == "" {
		responseID = programID
	}
	var deliveries [][]evidence.DeliveredLine
	var reads []tools.CommandSourceRead
	for _, part := range parts {
		proj, err := commandprogram.ProjectStreamMappings(ctx, run.memory, mappings, part.Start, int64(len(part.Data)), commandprogram.MappingExactSlice)
		if err != nil || proj == nil {
			continue
		}
		for _, group := range evidence.GroupDeliveries(messagereads.Without(proj.Mappings)) {
			var lines []evidence.DeliveredLine
			for _, m := range group {
				if m.OutputStartByte < 0 || m.OutputEndByte <= m.OutputStartByte || m.OutputEndByte > int64(len(part.Data)) {
					lines = nil
					break
				}
				delivered := part.Data[m.OutputStartByte:m.OutputEndByte]
				if !strings.HasPrefix(m.Source.SourceID, "record:") {
					reads = append(reads, tools.CommandSourceRead{Mapping: m, Delivered: delivered})
				}
				m.OutputStartByte += part.Start
				m.OutputEndByte += part.Start
				lines = append(lines, evidence.DeliveredLine{Mapping: m, Bytes: delivered})
			}
			if len(lines) > 0 {
				deliveries = append(deliveries, lines)
			}
		}
		_ = proj.Close() // The deliveries hold copies.
	}
	tools.RememberCommandSourceDeliveries(ctx, run.tc, run.memory, reads)
	if r.SourceObserver == nil || r.Recorder == nil {
		return
	}
	admission := r.sessionResources(run.tc.Identity.SessionID)
	captured := capturedSource{largest: map[toolcontract.SourcePin]int{}}
	defer captured.close()
	for _, lines := range deliveries {
		source := lines[0].Mapping.Source
		captured.largest[source] = max(captured.largest[source], deliveredBytes(lines))
	}
	var shown []evidence.ShownRecord
	for _, lines := range deliveries {
		if strings.HasPrefix(lines[0].Mapping.Source.SourceID, "record:") {
			if row, credited := commitRecordDelivery(ctx, r.Recorder, admission, run, r.SourceObserver, programID, ref, responseID, lines, creditedRecords); credited {
				shown = append(shown, row)
			}
			continue
		}
		commitSourceDelivery(ctx, r.Recorder, admission, run, r.SourceObserver, programID, ref, responseID, &captured, lines)
	}
	if r.RecordSources == nil || len(shown) == 0 {
		return
	}
	// Without its locations the answer is still whole and citable.
	sources, err := r.RecordSources(ctx, run.tc, shown)
	if err != nil {
		slog.WarnContext(ctx, "locations of shown records not read", "session_id", run.tc.Identity.SessionID, "program_id", programID, "error", err)
		return
	}
	run.tc.RecordSourceContext(sources)
}

// commitRecordDelivery credits one delivered record row, once in a stream.
func commitRecordDelivery(ctx context.Context, recorder *invocation.SQLRecorder, admission invocation.ProgramFeedbackAdmission, run *programRun, observer invocation.ProgramSourceObserver, programID, ref, responseID string, lines []evidence.DeliveredLine, credited map[string]bool) (row evidence.ShownRecord, ok bool) {
	first := lines[0].Mapping
	relName, identity, named := evidence.ParseRecordSourcePin(first.Source.SourceID)
	if !named {
		return row, false
	}
	rel, known := recordrelations.Lookup(relName)
	if !known || !rel.Evidence.Carried() {
		return row, false
	}
	if credited[first.Source.SourceID] {
		return row, false
	}
	merged, delivered, whole := evidence.JoinRecordFragments(lines)
	if !whole {
		return row, false
	}
	last := lines[len(lines)-1].Mapping
	deliveryID := fmt.Sprintf("%s:%d:%d", ref, first.OutputStartByte, last.OutputEndByte)
	obs, err := evidence.ConfirmDeliveredRecord(relName, identity, string(rel.Evidence.Kind), first.Source, delivered, merged, responseID, deliveryID)
	if err != nil {
		return row, false
	}
	delivery := invocation.ProgramSourceDelivery{
		SessionID:       run.tc.Identity.SessionID,
		ProgramID:       programID,
		OutputReference: ref,
		Observation:     obs,
		OutputStartByte: first.OutputStartByte,
		OutputEndByte:   last.OutputEndByte,
	}
	settlement, _ := recorder.CommitProgramSourceDelivery(ctx, delivery, observer, admission)
	if strings.TrimSpace(settlement.SourceOwnerReference) == "" {
		return row, false
	}
	credited[first.Source.SourceID] = true
	tagRecordDelivery(run, settlement.SourceOwnerReference, relName, identity)
	row, err = evidence.NewShownRecord(relName, identity, delivered)
	if err != nil {
		return row, false
	}
	if rel.Name == recordrelations.ProcessDetails {
		// Only a row of an ended command holds content.
		run.tc.Effects.Out.AddShownEnd(owedresults.KindProcess.End(row.Identity[0]))
	}
	return row, true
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

// commitSourceDelivery records one delivered window as one observation.
func commitSourceDelivery(ctx context.Context, recorder *invocation.SQLRecorder, admission invocation.ProgramFeedbackAdmission, run *programRun, observer invocation.ProgramSourceObserver, programID, ref, responseID string, source *capturedSource, lines []evidence.DeliveredLine) {
	first, last := lines[0].Mapping, lines[len(lines)-1].Mapping
	if !source.load(ctx, run, first.Source) {
		return
	}
	relPath, captured := source.path, source.text
	deliveryID := fmt.Sprintf("%s:%d:%d", ref, first.OutputStartByte, last.OutputEndByte)
	var obs evidence.DeliveredSourceObservation
	var err error
	if first.PrintedLine != 0 {
		obs, err = evidence.ConfirmDeliveredLines(relPath, first.Source, captured, lines, responseID, deliveryID)
	} else {
		local := first
		local.OutputStartByte, local.OutputEndByte = 0, int64(deliveredBytes(lines))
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

// capturedSource holds the source of the delivery being recorded, so the
// deliveries of one source that follow each other share one reading of its file.
type capturedSource struct {
	// largest is the size of each source's largest delivery, which its admission covers.
	largest map[toolcontract.SourcePin]int
	pin     toolcontract.SourcePin
	path    string
	text    []byte
	release func()
	ok      bool
}

func (c *capturedSource) load(ctx context.Context, run *programRun, pin toolcontract.SourcePin) bool {
	if c.pin != pin {
		c.close()
		c.pin = pin
		c.path, c.text, c.release, c.ok = loadCapturedSourceForPin(ctx, run, pin, c.largest[pin])
	}
	return c.ok
}

func (c *capturedSource) close() {
	if c.release != nil {
		c.release()
	}
	c.text, c.release, c.ok = nil, nil, false
}

func deliveredBytes(lines []evidence.DeliveredLine) int {
	var n int
	for _, line := range lines {
		n += len(line.Bytes)
	}
	return n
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
	file, err := projectpaths.OpenForHost(location.Disk.Root, location.Disk.Rel)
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
	if _, enclosed := cls.pipe.(*opProvenanceTracker); enclosed {
		return tools.RecordSinkUnknown
	}
	switch {
	case cls.topLevel:
		return tools.RecordSinkStdout
	case cls.redirect != nil:
		return tools.RecordSinkRedirected
	case cls.pipe != nil:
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

// settleShownEnds states on the call's result the ends that sqlite3 wrote and
// the program printed.
func settleShownEnds(run *programRun) {
	if run.tc.Effects.Out == nil {
		return
	}
	var ends []tools.EmittedEnd
	run.tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		ends, out.RecordDeliveries.Ends = out.RecordDeliveries.Ends, nil
	})
	edges := run.snapshotPipeEdges()
	for _, emitted := range ends {
		if emitted.Sink == tools.RecordSinkStdout || emitted.Sink == tools.RecordSinkPiped && pipePrints(emitted.Pipe, edges) {
			run.tc.Effects.Out.AddShownEnd(emitted.End)
		}
	}
}

// pipePrints reports whether the stages after pipe end in the program's stdout.
func pipePrints(pipe any, edges map[any]pipeStageDisposition) bool {
	for range edges {
		edge, ok := edges[pipe]
		if !ok || edge.topLevel {
			return ok
		}
		pipe = edge.nextPipe
	}
	return false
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
	emittedRoots := map[string][]string{}
	for _, pin := range emitted {
		emittedRoots[pin.SourceID] = append(emittedRoots[pin.SourceID], pin.RootID)
	}
	for sourceID := range creditedRecords {
		relName, id, ok := evidence.ParseRecordSourcePin(sourceID)
		if !ok {
			continue
		}
		roots := emittedRoots[sourceID]
		if len(roots) == 0 {
			evidence.RecordCreditedRecord(sessionID, evidence.RecordKey{Relation: relName, RecordID: id})
			continue
		}
		for _, rootID := range roots {
			evidence.RecordCreditedRecord(sessionID, evidence.RecordKey{Relation: relName, RootID: rootID, RecordID: id})
		}
	}
	recordUncredited := func(read tools.UncreditedRecordRead) {
		evidence.RecordUncreditedRecord(sessionID, evidence.UncreditedRecordEntry{
			Relation:     read.Relation,
			EvidenceKind: read.EvidenceKind,
			Reason:       read.Reason,
			RecordID:     read.RecordID,
			Database:     read.Database,
			Query:        schema.CitedRecordRead(read.Relation, read.RecordID),
			RootID:       read.RootID,
			ProgramID:    programID,
			Turn:         turn,
		})
	}
	type relationRoot struct{ relation, rootID string }
	seenUncredited := map[string]bool{}
	cutPinRelations := map[relationRoot]bool{}
	for _, pin := range emitted {
		if creditedRecords[pin.SourceID] || seenUncredited[pin.SourceID] {
			continue
		}
		reason := reasonForEmittedRecordPin(pin, inFinal, edges)
		if reason == "" {
			continue
		}
		seenUncredited[pin.SourceID] = true
		if reason == "cut" {
			cutPinRelations[relationRoot{relation: pin.Relation, rootID: pin.RootID}] = true
		}
		read := tools.UncreditedRecordRead{
			Relation:     pin.Relation,
			EvidenceKind: pin.EvidenceKind,
			Reason:       reason,
			RecordID:     pin.RecordID,
			Database:     pin.Database,
			RootID:       pin.RootID,
		}
		run.tc.Effects.Out.AddUncreditedRecordRead(read)
		recordUncredited(read)
	}
	for _, u := range existing {
		if u.RecordID == "" && u.Reason == "cut" && cutPinRelations[relationRoot{relation: u.Relation, rootID: u.RootID}] {
			continue
		}
		recordUncredited(u)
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
		if !ok || !rel.Evidence.Carried() {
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
		recordUncredited(read)
	}
}

// RecordShownSource records the lines of a file that the refusal of a tool outside
// a program shows as read, by the same rules as the refusal of an operation.
func (r *ProgramRuntime) RecordShownSource(ctx context.Context, tc tools.ToolContext, reject *toolrejection.ToolReject) {
	if r == nil || r.Projector == nil || reject == nil || reject.Shown == nil {
		return
	}
	screened, err := r.Projector.Text(ctx, captureprojection.Scope{ProjectID: tc.Identity.ProjectID, RootSessionID: tc.ChatSessionID(), SessionID: tc.Identity.SessionID}, reject.Shown.Path, tc.Effects.Secrets.ReferenceEchoes(reject.Shown.Text))
	if err != nil {
		slog.WarnContext(ctx, "the shown part of a file is not recorded as read", "error", err)
		return
	}
	run := &programRun{tc: tc, parentReceipt: tc.Invocation.ID}
	recordShownSource(ctx, run, r.SourceObserver, tc.Identity.ToolCallID, reject.Shown, "\n"+screened.Value)
}

// recordShownSource records the lines of a file that a refusal shows as read, up
// to the first byte that screening changed.
func recordShownSource(ctx context.Context, run *programRun, observer invocation.ProgramSourceObserver, operationID string, shown *toolrejection.ShownSource, rendered string) {
	if shown == nil || observer == nil {
		return
	}
	size := sort.Search(len(shown.Text), func(n int) bool { return !strings.Contains(rendered, "\n"+shown.Text[:n+1]) })
	for size > 0 && !utf8.ValidString(shown.Text[:size]) {
		size--
	}
	responseID := run.parentReceipt
	if responseID == "" {
		responseID = operationID
	}
	obs, err := evidence.ConfirmDeliveredSource(shown.Path, shown.Source, shown.Captured, []byte(shown.Text[:size]), toolcontract.StreamSourceMapping{
		Source: shown.Source, SourceStartByte: int64(shown.Start), SourceEndByte: int64(shown.Start + size), OutputEndByte: int64(size),
	}, responseID, "refusal:"+operationID)
	if err != nil {
		slog.WarnContext(ctx, "the shown part of a file is not recorded as read", "error", err)
		return
	}
	reference, err := observer.CommitDeliveredSource(ctx, run.tc.Identity.SessionID, obs)
	if err != nil {
		slog.WarnContext(ctx, "the shown part of a file is not recorded as read", "error", err)
		return
	}
	tagDelivery(run, reference, shown.Path, obs)
}
