package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/observability"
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

// observeCredentialDelivery records each credential file whose text the call
// returns. Output that cannot be recorded is not returned.
func observeCredentialDelivery(ctx context.Context, run *programRun, parts []deliveredOutputPart, mappings []toolcontract.StreamSourceMapping) error {
	delivered := make(map[toolcontract.SourcePin]*strings.Builder)
	var sources []toolcontract.SourcePin
	for _, part := range parts {
		partEnd := part.start + int64(len(part.data))
		for _, m := range mappings {
			start, end := max(m.OutputStartByte, part.start), min(m.OutputEndByte, partEnd)
			if end <= start {
				continue
			}
			text := delivered[m.Source]
			if text == nil {
				text = &strings.Builder{}
				delivered[m.Source] = text
				sources = append(sources, m.Source)
			}
			text.Write(part.data[start-part.start : end-part.start])
		}
	}
	for _, source := range sources {
		if err := tools.ObserveCommandCredentialDelivery(ctx, run.tc, source, delivered[source].String()); err != nil {
			return fmt.Errorf("record credential file delivery: %w", err)
		}
	}
	return nil
}

func (r *ProgramRuntime) commitStreamSourceDeliveries(ctx context.Context, run *programRun, programID, ref string, screenedBytes []byte, mappings []toolcontract.StreamSourceMapping, ranges [][2]int64) {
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
		for _, group := range groupNumberedDeliveries(proj.Mappings) {
			var lines []evidence.DeliveredLine
			for _, m := range group {
				streamStart, streamEnd := winStart+m.OutputStartByte, winStart+m.OutputEndByte
				if streamStart < winStart || streamEnd <= streamStart || streamEnd-winStart > int64(len(screenedBytes)) {
					lines = nil
					break
				}
				delivered := screenedBytes[streamStart-winStart : streamEnd-winStart]
				tools.RememberCommandSourceDelivery(ctx, run.tc, run.memory, m, delivered)
				local := m
				local.OutputStartByte, local.OutputEndByte = streamStart, streamEnd
				lines = append(lines, evidence.DeliveredLine{Mapping: local, Bytes: delivered})
			}
			if len(lines) == 0 || observer == nil || r.Recorder == nil {
				continue
			}
			r.commitSourceDelivery(ctx, run, observer, programID, ref, responseID, lines)
		}
		_ = proj.Close()
	}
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
		}
		groups = append(groups, []toolcontract.StreamSourceMapping{m})
	}
	return groups
}

// commitSourceDelivery records one delivered window as one observation.
func (r *ProgramRuntime) commitSourceDelivery(ctx context.Context, run *programRun, observer invocation.ProgramSourceObserver, programID, ref, responseID string, lines []evidence.DeliveredLine) {
	first, last := lines[0].Mapping, lines[len(lines)-1].Mapping
	if strings.HasPrefix(first.Source.SourceID, "disk:") {
		if scratchRel, ok := run.scratchRelPath(strings.TrimPrefix(first.Source.SourceID, "disk:")); ok {
			assessment, checked, inspectErr := run.inspectScratchCustody(scratchRel)
			if inspectErr != nil || !checked || !assessment.Found || assessment.Mutated || assessment.PendingIntent || !assessment.ExactMappingValid {
				return
			}
		}
	}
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
	settlement, commitErr := r.Recorder.CommitProgramSourceDelivery(ctx, delivery, observer, r.sessionResources(run.tc.Identity.SessionID))
	if commitErr == nil {
		tagDelivery(run, settlement.SourceOwnerReference, relPath, obs)
		recordDeliveredRead(run, first.Source, obs)
		recordSourceNavReadDelivery(ctx, run, first.Source, captured, obs)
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

const (
	maxAreaSampleNames       = 6
	maxAreaDirEntries        = 256
	sourceNavPrepareHeadroom = 10 * time.Millisecond
	maxAreaCaptureBudget     = 8 * time.Millisecond
)

// recordSourceNavReadDelivery captures typed read and area observations
// from one confirmed mapped command source delivery on an attached root.
func recordSourceNavReadDelivery(ctx context.Context, run *programRun, pin toolcontract.SourcePin, captured []byte, obs evidence.DeliveredSourceObservation) {
	if run == nil || run.tc.Host.SourceNavDisabled || run.tc.Effects.Out == nil || len(captured) == 0 || len(captured) > sourcenav.MaxRevisionBytes {
		return
	}
	if !strings.HasPrefix(pin.SourceID, "disk:") || strings.TrimSpace(pin.SHA256) == "" {
		return
	}
	location, ok := run.tc.ResolveSourceCapture(pin.SourceID)
	if !ok {
		return
	}
	absPath := filepath.Join(location.Disk.Root, location.Disk.Rel)
	root, rel, inside := run.tc.SourceLocation(absPath)
	if !inside || rel == "" {
		return
	}
	fact := obs.Record().SourceDelivery
	if fact.StartLine < 1 || fact.EndLine < fact.StartLine {
		return
	}
	viewID := strings.TrimSpace(string(run.tc.Source.ProjectRootBranches[root.ID]))
	if viewID == "" {
		viewID = strings.TrimSpace(string(run.tc.Source.ProjectSourceBranch))
	}
	if viewID == "" {
		viewID = "primary"
	}

	nav := &run.tc.Effects.Out.Facts.SourceNav
	if nav.InvocationID == "" {
		nav.InvocationID = firstNonEmptyStr(strings.TrimSpace(run.tc.Invocation.ID), strings.TrimSpace(run.tc.Identity.ToolCallID))
	}

	firstLine, lastLine, clipped := sourcenav.CompleteDeliveredLineInterval(captured, fact.SourceStartByte, fact.SourceEndByte)
	if clipped {
		nav.Reads = append(nav.Reads, guidance.SourceNavReadWindow{
			RootID: root.ID, ViewID: viewID, Path: rel, Revision: pin.SHA256,
			FirstLine: fact.StartLine, LastLine: fact.EndLine, Clipped: true,
		})
		return
	}
	dirRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if dirRel == "" {
		dirRel = "."
	}
	// Bind directory listing strictly to the captured view's root; never mix
	// live workspace disk metadata into a non-primary overlay view.
	viewRoot := filepath.Clean(location.Disk.Root)
	allowDiskMetadata := viewRoot != "" && (viewID == "primary" || viewRoot != filepath.Clean(root.Path))
	in := areaReadInput{
		rootID:            root.ID,
		viewRoot:          viewRoot,
		viewID:            viewID,
		dirRel:            dirRel,
		fileRel:           rel,
		revision:          pin.SHA256,
		firstLine:         firstLine,
		lastLine:          lastLine,
		captured:          captured,
		allowDiskMetadata: allowDiskMetadata,
	}
	result, completed := commandReadParses.record(ctx, nav, in)
	if !completed {
		return
	}
	in.generated = sourcenav.DetectGeneratedSource(result.lang, captured) == sourcenav.GeneratedDeclared

	// Phase 2 (Priority 3: SOURCE_AREA_CONTEXT): always keep area eligibility
	// intact (including Arm B where SOURCE_READ_CONTEXT is disabled and nested
	// inner units), spending only a short bounded sub-budget while reserving
	// headroom before the 25ms cap for post-invoke Prepare.
	collectOptionalAreaRead(ctx, run, nav, in, result.lang, result.callables)
}

func collectOptionalAreaRead(
	ctx context.Context,
	run *programRun,
	nav *guidance.SourceNavObservation,
	in areaReadInput,
	lang string,
	declaredCallables []string,
) {
	collectOptionalAreaReadWithAllow(ctx, nav, in, lang, declaredCallables, func(areaCtx context.Context, targetAbs string) bool {
		return run.tc.CheckPathPolicy(areaCtx, targetAbs, false) == nil
	})
}

func collectOptionalAreaReadWithAllow(
	ctx context.Context,
	nav *guidance.SourceNavObservation,
	in areaReadInput,
	lang string,
	declaredCallables []string,
	allowRead func(context.Context, string) bool,
) {
	areaCtx, areaCancel, ok := optionalNavWorkContext(ctx, nav, sourceNavPrepareHeadroom, maxAreaCaptureBudget)
	if !ok {
		if len(declaredCallables) > 0 && in.firstLine >= 1 && in.lastLine >= in.firstLine {
			nav.AreaReads = append(nav.AreaReads, guidance.SourceNavAreaRead{
				RootID:            in.rootID,
				ViewID:            in.viewID,
				Dir:               in.dirRel,
				Path:              in.fileRel,
				Revision:          in.revision,
				FirstLine:         in.firstLine,
				LastLine:          in.lastLine,
				ObservedLines:     in.lastLine - in.firstLine + 1,
				Generated:         in.generated,
				Language:          lang,
				DeclaredCallables: declaredCallables,
			})
		}
		return
	}
	areaStart := time.Now()
	if allowRead != nil {
		in.allowRead = func(targetAbs string) bool {
			return allowRead(areaCtx, targetAbs)
		}
	}
	area := collectAreaDiskMetadata(areaCtx, in, lang, declaredCallables)
	nav.CaptureWorkElapsed += time.Since(areaStart)
	areaCancel()
	if area.ObservedLines > 0 {
		nav.AreaReads = append(nav.AreaReads, area)
	}
}

func optionalNavWorkContext(ctx context.Context, nav *guidance.SourceNavObservation, reserve, capBudget time.Duration) (context.Context, context.CancelFunc, bool) {
	if nav == nil || !readParseActive(ctx) {
		return nil, nil, false
	}
	remaining := sourcenav.DefaultForegroundBudget - nav.CaptureWorkElapsed - reserve
	if remaining <= 0 {
		return nil, nil, false
	}
	if capBudget > 0 && remaining > capBudget {
		remaining = capBudget
	}
	now := time.Now()
	if nav.CaptureDeadline.IsZero() {
		nav.CaptureDeadline = now.Add(sourcenav.DefaultForegroundBudget - nav.CaptureWorkElapsed)
	}
	deadline := now.Add(remaining)
	if nav.CaptureWorkElapsed == 0 && nav.CaptureDeadline.Before(deadline) {
		deadline = nav.CaptureDeadline
	}
	if !now.Before(deadline) {
		return nil, nil, false
	}
	areaCtx, cancel := context.WithDeadline(ctx, deadline)
	return areaCtx, cancel, true
}

type areaReadInput struct {
	rootID            string
	viewRoot          string
	viewID            string
	dirRel            string
	fileRel           string
	revision          string
	firstLine         int
	lastLine          int
	generated         bool
	captured          []byte
	reusedParsed      *guidance.SourceNavParsedUnits
	allowDiskMetadata bool
	allowRead         func(absPath string) bool
}

// Shared grammar initialization and query compilation can outlive a context.
// Admit at most eight concurrent misses (at most 1 MiB of owned source copies).
// Never queue optional navigation behind another command.
var commandReadParses = readParsePool{
	slots: make(chan struct{}, 8),
	parse: parseSourceNavUnits,
}

type readParsePool struct {
	slots chan struct{}
	parse func(context.Context, areaReadInput) (string, []string, *guidance.SourceNavParsedUnits)
}

type readParseResult struct {
	source    []byte
	lang      string
	callables []string
	units     *guidance.SourceNavParsedUnits
}

// Record the delivered span even if optional analysis cannot start. Leave
// SourceBytes absent on a miss so Prepare cannot retry an unbounded parse.
// Only this foreground owner may populate the observation and its cache.
func (pool readParsePool) record(ctx context.Context, nav *guidance.SourceNavObservation, in areaReadInput) (readParseResult, bool) {
	nav.Reads = append(nav.Reads, guidance.SourceNavReadWindow{
		RootID: in.rootID, ViewID: in.viewID, Path: in.fileRel, Revision: in.revision,
		FirstLine: in.firstLine, LastLine: in.lastLine,
	})
	parseCtx, cancel, admitted := optionalNavWorkContext(ctx, nav, 0, 0)
	if !admitted {
		return readParseResult{}, false
	}
	defer cancel()
	started := time.Now()
	if source, parsed, ok := nav.LookupReadCache(in.rootID, in.viewID, in.fileRel, in.revision); ok {
		in.captured, in.reusedParsed = source, parsed
	}
	result, completed := pool.capture(parseCtx, in)
	nav.CaptureWorkElapsed += time.Since(started)
	if !readParseActive(parseCtx) {
		nav.CaptureWorkElapsed = max(nav.CaptureWorkElapsed, sourcenav.DefaultForegroundBudget)
		return readParseResult{}, false
	}
	if completed && result.units != nil {
		w := &nav.Reads[len(nav.Reads)-1]
		w.SourceBytes, w.ParsedUnits = result.source, result.units
		if in.reusedParsed == nil {
			nav.StoreReadCache(in.rootID, in.viewID, in.fileRel, in.revision, result.source, result.units)
		}
	}
	return result, completed
}

func readParseActive(ctx context.Context) bool {
	deadline, timed := ctx.Deadline()
	return ctx.Err() == nil && (!timed || time.Now().Before(deadline))
}

func (pool readParsePool) capture(ctx context.Context, in areaReadInput) (readParseResult, bool) {
	if !readParseActive(ctx) {
		return readParseResult{}, false
	}
	if in.reusedParsed != nil {
		lang, names, units := parseSourceNavUnits(ctx, in)
		return readParseResult{in.captured, lang, names, units}, readParseActive(ctx)
	}
	select {
	case pool.slots <- struct{}{}:
	default:
		return readParseResult{}, false
	}

	// Clone before the caller can release the command's capture reservation.
	// Do not give the worker access to the live invocation or directory policy.
	input := areaReadInput{
		rootID: in.rootID, viewID: in.viewID, fileRel: in.fileRel, revision: in.revision,
		firstLine: in.firstLine, lastLine: in.lastLine, captured: bytes.Clone(in.captured),
	}
	ready := make(chan readParseResult, 1)
	go func() {
		defer func() {
			// A parser panic on this goroutine cannot unwind to command recovery.
			if recovered := recover(); recovered != nil {
				observability.LogRecoveredPanic("command.read_parse", recovered)
			}
			<-pool.slots
			close(ready)
		}()
		if !readParseActive(ctx) {
			return
		}
		lang, names, units := pool.parse(ctx, input)
		if readParseActive(ctx) {
			ready <- readParseResult{input.captured, lang, names, units}
		}
	}()
	select {
	case <-ctx.Done():
	case result, ok := <-ready:
		if ok && readParseActive(ctx) {
			return result, true
		}
	}
	return readParseResult{}, false
}

func parseSourceNavUnits(ctx context.Context, in areaReadInput) (string, []string, *guidance.SourceNavParsedUnits) {
	if len(in.captured) == 0 || ctx.Err() != nil {
		return "", nil, nil
	}
	if in.reusedParsed != nil && !in.reusedParsed.UnitsTruncated {
		lang := strings.ToLower(strings.TrimSpace(in.reusedParsed.Language))
		var callables []string
		if filekind.IsCallableLanguage(lang) {
			callables = callablesFromParsedUnits(in.reusedParsed.Units, in.firstLine, in.lastLine, lang)
		}
		return lang, callables, in.reusedParsed
	}
	lang, callables, parsed := extractDeclaredCallablesAndUnits(ctx, in)
	if !filekind.IsCallableLanguage(lang) {
		callables = nil
	}
	return lang, callables, parsed
}

func collectAreaDiskMetadata(ctx context.Context, in areaReadInput, lang string, declaredCallables []string) guidance.SourceNavAreaRead {
	if ctx.Err() != nil || in.firstLine < 1 || in.lastLine < in.firstLine {
		return guidance.SourceNavAreaRead{}
	}
	observedLines := in.lastLine - in.firstLine + 1

	var directFiles, directDirs int
	var countsKnown, truncated bool
	var samples []string
	var guides []string

	if in.allowDiskMetadata && in.viewRoot != "" {
		if rootFS, err := os.OpenRoot(in.viewRoot); err == nil {
			defer func() { _ = rootFS.Close() }()
			directFiles, directDirs, countsKnown, truncated, samples = collectAuthorizedDirEntries(ctx, rootFS, in.viewRoot, in.dirRel, in.allowRead)
			if ctx.Err() == nil {
				guides = findNearestGuides(ctx, rootFS, in.viewRoot, in.dirRel, in.allowRead)
			}
		}
	}
	if !countsKnown && len(guides) == 0 && len(declaredCallables) == 0 {
		return guidance.SourceNavAreaRead{}
	}

	return guidance.SourceNavAreaRead{
		RootID:            in.rootID,
		ViewID:            in.viewID,
		Dir:               in.dirRel,
		Path:              in.fileRel,
		Revision:          in.revision,
		FirstLine:         in.firstLine,
		LastLine:          in.lastLine,
		ObservedLines:     observedLines,
		Generated:         in.generated,
		DirectFiles:       directFiles,
		DirectDirs:        directDirs,
		CountsKnown:       countsKnown,
		CountsTruncated:   truncated,
		SampleNames:       samples,
		NearestGuides:     guides,
		Language:          lang,
		DeclaredCallables: declaredCallables,
	}
}

// noSymlinkAncestors verifies that every component of rel under rootFS is a
// real directory (never a symlink) before listing or probing guides.
func noSymlinkAncestors(rootFS *os.Root, dirRel string) (string, bool) {
	clean := filepath.Clean(filepath.FromSlash(dirRel))
	if clean == "" || clean == "." {
		return ".", true
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	parts := strings.Split(clean, string(filepath.Separator))
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = filepath.Join(cur, p)
		}
		info, err := rootFS.Lstat(cur)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
	}
	return clean, true
}

func collectAuthorizedDirEntries(
	ctx context.Context,
	rootFS *os.Root,
	viewRoot, dirRel string,
	allowRead func(absPath string) bool,
) (directFiles, directDirs int, countsKnown, truncated bool, samples []string) {
	relDir, ok := noSymlinkAncestors(rootFS, dirRel)
	if !ok {
		return 0, 0, false, false, nil
	}
	var absDir string
	if relDir == "." {
		absDir = viewRoot
	} else {
		absDir = filepath.Join(viewRoot, relDir)
	}
	f, err := rootFS.Open(relDir)
	if err != nil {
		return 0, 0, false, false, nil
	}
	defer func() { _ = f.Close() }()

	// Bounded single-batch ReadDir(maxAreaDirEntries+1) avoids reading giant
	// directories into memory and detects truncation so counts are never
	// reported as exact when truncated.
	entries, err := f.ReadDir(maxAreaDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, false, false, nil
	}
	truncated = len(entries) > maxAreaDirEntries
	if truncated {
		entries = entries[:maxAreaDirEntries]
	}

	for _, e := range entries {
		if ctx.Err() != nil {
			return 0, 0, false, false, nil
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		// Never disclose symlinked entries.
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		entryAbs := filepath.Join(absDir, name)
		if allowRead != nil && !allowRead(entryAbs) {
			continue
		}
		if e.IsDir() {
			directDirs++
		} else {
			directFiles++
		}
		if len(samples) < maxAreaSampleNames {
			samples = append(samples, name)
		}
	}
	sort.Strings(samples)
	return directFiles, directDirs, true, truncated, samples
}

// extractDeclaredCallablesAndUnits extracts deduplicated callable declaration
// names overlapping [in.firstLine, in.lastLine] and retains the successful
// structural parse bound to exact (rootID, viewID, fileRel, revision) identity
// for reuse by post-invoke SOURCE_READ_CONTEXT evaluation in the same invocation.
func extractDeclaredCallablesAndUnits(ctx context.Context, in areaReadInput) (string, []string, *guidance.SourceNavParsedUnits) {
	if in.firstLine < 1 || in.lastLine < in.firstLine {
		return "", nil, nil
	}
	out := repomap.TagsFromBytes(ctx, in.fileRel, in.captured)
	if out.Failure != nil || ctx.Err() != nil {
		return "", nil, nil
	}
	lang := strings.ToLower(strings.TrimSpace(out.Language))
	if lang == "" || out.Skip.NoGrammar > 0 {
		return "", nil, nil
	}
	units := make([]guidance.SourceNavStructuralUnit, len(out.Units))
	for i, u := range out.Units {
		units[i] = guidance.SourceNavStructuralUnit{
			Kind:      u.Kind,
			Name:      u.Name,
			NameLine:  u.NameLine,
			FirstLine: u.FirstLine,
			LastLine:  u.LastLine,
			StartByte: u.StartByte,
			EndByte:   u.EndByte,
			Named:     u.Named,
		}
	}
	parsed := &guidance.SourceNavParsedUnits{
		RootID:         in.rootID,
		ViewID:         in.viewID,
		Path:           in.fileRel,
		Revision:       in.revision,
		Language:       lang,
		Units:          units,
		UnitsTruncated: out.UnitsTruncated,
	}
	parsed.DeclarationCounts = make(map[string]int, len(out.Definitions))
	for _, def := range out.Definitions {
		if name := filekind.NormalizeIdentifier(lang, def.Name); name != "" {
			parsed.DeclarationCounts[name]++
		}
	}
	if len(out.Callables) == 0 {
		return lang, nil, parsed
	}
	seen := make(map[string]struct{}, len(out.Callables))
	names := make([]string, 0, len(out.Callables))
	for _, c := range out.Callables {
		if c.FirstLine < 1 || c.LastLine < c.FirstLine {
			continue
		}
		if c.LastLine < in.firstLine || c.FirstLine > in.lastLine {
			continue
		}
		norm := filekind.NormalizeIdentifier(lang, c.Name)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		names = append(names, c.Name)
	}
	return lang, names, parsed
}

func callablesFromParsedUnits(units []guidance.SourceNavStructuralUnit, firstLine, lastLine int, lang string) []string {
	if len(units) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(units))
	var names []string
	for _, u := range units {
		if !u.Named || (u.Kind != "function" && u.Kind != "method") {
			continue
		}
		if u.FirstLine < 1 || u.LastLine < u.FirstLine || u.LastLine < firstLine || u.FirstLine > lastLine {
			continue
		}
		norm := filekind.NormalizeIdentifier(lang, u.Name)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		names = append(names, u.Name)
	}
	return names
}

func findNearestGuides(ctx context.Context, rootFS *os.Root, viewRoot, dirRel string, allowRead func(absPath string) bool) []string {
	if rootFS == nil || viewRoot == "" || ctx.Err() != nil {
		return nil
	}
	cur, ok := noSymlinkAncestors(rootFS, dirRel)
	if !ok {
		return nil
	}
	var guides []string
	seen := make(map[string]bool)
	for depth := 0; depth < 16; depth++ {
		if ctx.Err() != nil {
			break
		}
		var absDir string
		if cur == "." {
			absDir = viewRoot
		} else {
			absDir = filepath.Join(viewRoot, cur)
		}
		for _, candidate := range []string{"AGENTS.md", "README.md", "README"} {
			full := filepath.Join(absDir, candidate)
			if allowRead != nil && !allowRead(full) {
				continue
			}
			relPath := candidate
			if cur != "." {
				relPath = filepath.Join(cur, candidate)
			}
			// Use rootFS.Lstat + IsRegular so symlinked ancestors or guides are never disclosed.
			if info, err := rootFS.Lstat(relPath); err == nil && info.Mode().IsRegular() {
				slashRel := filepath.ToSlash(relPath)
				if !seen[slashRel] {
					seen[slashRel] = true
					guides = append(guides, slashRel)
				}
			}
		}
		if cur == "." || len(guides) >= 2 {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return guides
}

// ObservedAreaReadInput describes one authorized, revision-verified workspace
// read fed through the shared bounded parse pool and directory metadata owner.
type ObservedAreaReadInput struct {
	RootID, ViewRoot, ViewID, FileRel, Revision string
	FirstLine, LastLine                         int
	Captured                                    []byte
	AllowDiskMetadata                           bool
	AllowRead                                   func(ctx context.Context, absPath string) bool
}

// RecordObservedAreaRead feeds an authorized, revision-verified workspace read
// (such as a guest-only Python read) through the shared bounded parse pool,
// content-aware identity, read cache, generated detection, and directory
// metadata owner used by command reads, without recording a read window.
func RecordObservedAreaRead(ctx context.Context, nav *guidance.SourceNavObservation, in ObservedAreaReadInput) {
	if nav == nil || in.FirstLine < 1 || in.LastLine < in.FirstLine || len(in.Captured) == 0 {
		return
	}
	dirRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(in.FileRel)))
	if dirRel == "" {
		dirRel = "."
	}
	areaIn := areaReadInput{
		rootID: in.RootID, viewRoot: filepath.Clean(in.ViewRoot), viewID: in.ViewID,
		dirRel: dirRel, fileRel: in.FileRel, revision: in.Revision,
		firstLine: in.FirstLine, lastLine: in.LastLine, captured: in.Captured,
		allowDiskMetadata: in.AllowDiskMetadata,
	}
	parseCtx, cancel, admitted := optionalNavWorkContext(ctx, nav, 0, 0)
	if !admitted {
		return
	}
	defer cancel()
	started := time.Now()
	if source, parsed, ok := nav.LookupReadCache(areaIn.rootID, areaIn.viewID, areaIn.fileRel, areaIn.revision); ok {
		areaIn.captured, areaIn.reusedParsed = source, parsed
	}
	result, completed := commandReadParses.capture(parseCtx, areaIn)
	nav.CaptureWorkElapsed += time.Since(started)
	if !readParseActive(parseCtx) {
		nav.CaptureWorkElapsed = max(nav.CaptureWorkElapsed, sourcenav.DefaultForegroundBudget)
		return
	}
	if !completed {
		return
	}
	if result.units != nil && areaIn.reusedParsed == nil {
		nav.StoreReadCache(areaIn.rootID, areaIn.viewID, areaIn.fileRel, areaIn.revision, result.source, result.units)
	}
	areaIn.generated = sourcenav.DetectGeneratedSource(result.lang, in.Captured) == sourcenav.GeneratedDeclared
	collectOptionalAreaReadWithAllow(ctx, nav, areaIn, result.lang, result.callables, in.AllowRead)
}
