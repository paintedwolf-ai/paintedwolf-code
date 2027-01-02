package toolhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type pythonReadGroupKey struct {
	rootID       string
	branch       string
	relPath      string
	diskSHA256   string
	documentID   string
	version      int64
	unsavedDraft bool
}

type pythonReadGroup struct {
	rec       pythondocuments.DocumentReadRecord
	ranges    []pythondocuments.ByteRange
	filter    pythondocuments.ReadLineFilter
	hasFilter bool
}

type shownOutputIndex struct {
	streams     [][]string
	probeHashes []uint64
}

type numberedLineCandidate struct {
	num  int
	text string
}

type sourceFileLine struct {
	startByte      int64
	contentEndByte int64
	endByte        int64
	text           string
	delivered      bool
	hasAlnum       bool
}

type lineRun struct {
	start int
	end   int
}

// recordPythonSourceDeliveries credits workspace file lines that Python both
// read and showed in the tool result's output, committing them as read#
// evidence handles and tagging the result with each handle and line range.
// Files with nothing shown in the output are skipped without re-reading disk.
func recordPythonSourceDeliveries(
	ctx context.Context,
	tc tools.ToolContext,
	programs *command.ProgramRuntime,
	roots []pythondocuments.HostRootConfig,
	rootSpecs []pythondocuments.RootSpec,
	resp *portablepython.ToolResponse,
) {
	if programs == nil || programs.SourceObserver == nil || resp == nil || resp.DocumentEvidence == nil || tc.Identity.SessionID == "" {
		return
	}
	responseID := strings.TrimSpace(tc.Invocation.ID)
	if responseID == "" {
		responseID = strings.TrimSpace(resp.ExecutionID)
	}
	if responseID == "" {
		responseID = strings.TrimSpace(tc.Identity.ToolCallID)
	}
	if responseID == "" {
		return
	}
	reads := resp.DocumentEvidence.Reads()
	if len(reads) == 0 {
		return
	}
	groups := groupPythonReads(reads, resp.DocumentEvidence)
	if len(groups) == 0 {
		return
	}
	outIdx := buildShownOutputIndex(resp.Stdout, resp.Stderr)
	if len(outIdx.probeHashes) == 0 {
		return
	}

	for _, group := range groups {
		if group.hasFilter && !group.filter.MayMatch(outIdx.probeHashes) {
			continue
		}
		displayPath, pin, raw, ok := loadPythonReadSource(ctx, tc, roots, rootSpecs, group.rec)
		if !ok || !utf8.Valid(raw) {
			continue
		}
		matchedRanges := matchShownSourceRuns(raw, group.ranges, outIdx.streams)
		if len(matchedRanges) == 0 {
			continue
		}
		for _, rng := range splitDeliveredRanges(raw, matchedRanges) {
			deliveryID := fmt.Sprintf("python:%s:%d:%d", group.rec.OperationID, rng.Start, rng.End)
			mapping := toolcontract.StreamSourceMapping{
				Source:          pin,
				SourceStartByte: rng.Start,
				SourceEndByte:   rng.End,
				OutputStartByte: 0,
				OutputEndByte:   rng.End - rng.Start,
			}
			obs, err := evidence.ConfirmDeliveredSource(displayPath, pin, raw, raw[rng.Start:rng.End], mapping, responseID, deliveryID)
			if err != nil {
				continue
			}
			handle, err := programs.SourceObserver.CommitDeliveredSource(ctx, tc.Identity.SessionID, obs)
			if err != nil {
				continue
			}
			handle = strings.TrimSpace(handle)
			if handle == "" {
				continue
			}
			fact := obs.Record().SourceDelivery
			if tc.Effects.Out != nil {
				tc.Effects.Out.AddSourceDelivery(tools.SourceDeliveryTag{
					Handle:   handle,
					Coverage: hostmarker.FormatEvidenceCoverage(displayPath, fact.StartLine, fact.EndLine),
				})
			}
		}
	}
}

func groupPythonReads(reads []pythondocuments.DocumentReadRecord, log *pythondocuments.EvidenceLog) []pythonReadGroup {
	var groups []pythonReadGroup
	byKey := make(map[pythonReadGroupKey]int, len(reads))
	for _, rec := range reads {
		if rec.BytesDeliveredToGuest <= 0 || len(rec.DeliveredRanges) == 0 || rec.Target.Namespace != pythonruntime.NamespaceWorkspace || rec.Revision.Absent {
			continue
		}
		key := pythonReadGroupKey{
			rootID:       rec.Target.RootID,
			branch:       rec.Target.Branch,
			relPath:      rec.Target.RelPath,
			diskSHA256:   rec.Revision.DiskSHA256,
			documentID:   rec.Revision.DocumentID,
			version:      rec.Revision.Version,
			unsavedDraft: rec.Revision.UnsavedDraft,
		}
		filter, ok := log.ReadFilter(rec.OperationID)
		populated := ok && filter.Populated()
		if idx, exists := byKey[key]; exists {
			g := &groups[idx]
			g.ranges = append(g.ranges, rec.DeliveredRanges...)
			if g.hasFilter && populated {
				g.filter.Merge(filter)
			} else {
				g.hasFilter = false
			}
			continue
		}
		byKey[key] = len(groups)
		groups = append(groups, pythonReadGroup{
			rec:       rec,
			ranges:    append([]pythondocuments.ByteRange(nil), rec.DeliveredRanges...),
			filter:    filter,
			hasFilter: populated,
		})
	}
	return groups
}

func splitOutputStreamLines(s string) []string {
	if s == "" {
		return nil
	}
	rawLines := strings.Split(s, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	for i, line := range rawLines {
		rawLines[i] = strings.TrimSuffix(line, "\r")
	}
	return rawLines
}

func numberedLineCandidates(outLine string) []numberedLineCandidate {
	var cands []numberedLineCandidate
	add := func(num int, text string) {
		for _, existing := range cands {
			if existing.num == num && existing.text == text {
				return
			}
		}
		cands = append(cands, numberedLineCandidate{num: num, text: text})
	}
	for i := 0; i < len(outLine); {
		if outLine[i] < '0' || outLine[i] > '9' {
			i++
			continue
		}
		start := i
		for i < len(outLine) && outLine[i] >= '0' && outLine[i] <= '9' {
			i++
		}
		rest := outLine[i:]
		if len(rest) == 0 {
			continue
		}
		num, err := strconv.Atoi(outLine[start:i])
		if err != nil {
			continue
		}
		switch rest[0] {
		case '\t':
			add(num, rest[1:])
		case ':', '|':
			add(num, rest[1:])
			if len(rest) > 1 && (rest[1] == ' ' || rest[1] == '\t') {
				add(num, rest[2:])
			}
		case ' ':
			add(num, rest[1:])
			trimmed := strings.TrimLeft(rest, " ")
			if len(trimmed) > 0 && (trimmed[0] == '|' || trimmed[0] == ':') {
				after := trimmed[1:]
				add(num, after)
				if len(after) > 0 && (after[0] == ' ' || after[0] == '\t') {
					add(num, after[1:])
				}
			} else if trimmed != rest[1:] {
				add(num, trimmed)
			}
		case ')', ']':
			if len(rest) > 1 && (rest[1] == ' ' || rest[1] == '\t') {
				add(num, rest[2:])
			}
		}
	}
	return cands
}

func buildShownOutputIndex(stdout, stderr string) shownOutputIndex {
	var idx shownOutputIndex
	for _, s := range []string{stdout, stderr} {
		if lines := splitOutputStreamLines(s); len(lines) > 0 {
			idx.streams = append(idx.streams, lines)
		}
	}
	if len(idx.streams) == 0 {
		return idx
	}
	seen := make(map[uint64]struct{})
	addProbe := func(s string) {
		if !pythondocuments.HasLetterOrDigit(s) {
			return
		}
		h := pythondocuments.LineHash(s)
		if _, ok := seen[h]; !ok {
			seen[h] = struct{}{}
			idx.probeHashes = append(idx.probeHashes, h)
		}
	}
	for _, lines := range idx.streams {
		for _, line := range lines {
			addProbe(line)
			for _, cand := range numberedLineCandidates(line) {
				addProbe(cand.text)
			}
		}
	}
	return idx
}

func mergeDeliveredByteRanges(size int64, ranges []pythondocuments.ByteRange) []pythondocuments.ByteRange {
	if size == 0 || len(ranges) == 0 {
		return nil
	}
	cleaned := make([]pythondocuments.ByteRange, 0, len(ranges))
	for _, r := range ranges {
		start := max(r.Start, 0)
		end := min(r.End, size)
		if end > start {
			cleaned = append(cleaned, pythondocuments.ByteRange{Start: start, End: end})
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	sort.Slice(cleaned, func(i, j int) bool {
		if cleaned[i].Start != cleaned[j].Start {
			return cleaned[i].Start < cleaned[j].Start
		}
		return cleaned[i].End < cleaned[j].End
	})
	merged := []pythondocuments.ByteRange{cleaned[0]}
	for _, r := range cleaned[1:] {
		last := &merged[len(merged)-1]
		if r.Start <= last.End {
			last.End = max(last.End, r.End)
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}

func rangeCovers(merged []pythondocuments.ByteRange, start, end int64) bool {
	if end <= start {
		for _, r := range merged {
			if r.Start <= start && start <= r.End {
				return true
			}
		}
		return false
	}
	for _, r := range merged {
		if r.Start <= start && end <= r.End {
			return true
		}
		if r.Start > start {
			return false
		}
	}
	return false
}

func parseSourceFileLines(raw []byte, deliveredRanges []pythondocuments.ByteRange) []sourceFileLine {
	merged := mergeDeliveredByteRanges(int64(len(raw)), deliveredRanges)
	if len(merged) == 0 {
		return nil
	}
	var lines []sourceFileLine
	pos := int64(0)
	size := int64(len(raw))
	for pos < size {
		nl := bytes.IndexByte(raw[pos:], '\n')
		var contentEnd, end int64
		if nl < 0 {
			contentEnd = size
			end = size
		} else {
			contentEnd = pos + int64(nl)
			end = contentEnd + 1
		}
		textEnd := contentEnd
		if textEnd > pos && raw[textEnd-1] == '\r' {
			textEnd--
		}
		text := string(raw[pos:textEnd])
		lines = append(lines, sourceFileLine{
			startByte:      pos,
			contentEndByte: contentEnd,
			endByte:        end,
			text:           text,
			delivered:      rangeCovers(merged, pos, contentEnd),
			hasAlnum:       pythondocuments.HasLetterOrDigit(text),
		})
		pos = end
	}
	return lines
}

func lineMatchesShown(outLine string, cands []numberedLineCandidate, k int, fileText string) bool {
	if outLine == fileText {
		return true
	}
	for _, c := range cands {
		if (c.num == k+1 || c.num == k) && c.text == fileText {
			return true
		}
	}
	return false
}

// matchShownSourceRuns finds every consecutive run of delivered whole lines in
// raw that stands in the shown output streams, either verbatim or carrying that
// line's number (1-based or 0-based) followed by separators and the whole line.
// Lines without a letter or digit never start or form a run on their own.
func matchShownSourceRuns(raw []byte, deliveredRanges []pythondocuments.ByteRange, streams [][]string) []pythondocuments.ByteRange {
	fileLines := parseSourceFileLines(raw, deliveredRanges)
	if len(fileLines) == 0 {
		return nil
	}
	exactMap := make(map[string][]int)
	for k, fl := range fileLines {
		if !fl.delivered || !fl.hasAlnum {
			continue
		}
		exactMap[fl.text] = append(exactMap[fl.text], k)
	}
	if len(exactMap) == 0 {
		return nil
	}

	var runs []lineRun
	for _, outLines := range streams {
		active := make(map[int]int)
		for _, outLine := range outLines {
			cands := numberedLineCandidates(outLine)
			nextActive := make(map[int]int)
			for k, startK := range active {
				if k+1 < len(fileLines) && fileLines[k+1].delivered && lineMatchesShown(outLine, cands, k+1, fileLines[k+1].text) {
					if prev, exists := nextActive[k+1]; !exists || startK < prev {
						nextActive[k+1] = startK
					}
				} else {
					runs = append(runs, lineRun{start: startK, end: k})
				}
			}
			for _, k := range exactMap[outLine] {
				if _, exists := nextActive[k]; !exists {
					nextActive[k] = k
				}
			}
			for _, c := range cands {
				if c.num >= 1 && c.num-1 < len(fileLines) {
					k := c.num - 1
					if fl := fileLines[k]; fl.delivered && fl.hasAlnum && fl.text == c.text {
						if _, exists := nextActive[k]; !exists {
							nextActive[k] = k
						}
					}
				}
				if c.num >= 0 && c.num < len(fileLines) {
					k := c.num
					if fl := fileLines[k]; fl.delivered && fl.hasAlnum && fl.text == c.text {
						if _, exists := nextActive[k]; !exists {
							nextActive[k] = k
						}
					}
				}
			}
			active = nextActive
		}
		for k, startK := range active {
			runs = append(runs, lineRun{start: startK, end: k})
		}
	}
	if len(runs) == 0 {
		return nil
	}
	sort.Slice(runs, func(i, j int) bool {
		if runs[i].start != runs[j].start {
			return runs[i].start < runs[j].start
		}
		return runs[i].end < runs[j].end
	})
	mergedRuns := []lineRun{runs[0]}
	for _, r := range runs[1:] {
		last := &mergedRuns[len(mergedRuns)-1]
		if r.start <= last.end {
			last.end = max(last.end, r.end)
		} else {
			mergedRuns = append(mergedRuns, r)
		}
	}
	out := make([]pythondocuments.ByteRange, 0, len(mergedRuns))
	for _, r := range mergedRuns {
		out = append(out, pythondocuments.ByteRange{
			Start: fileLines[r.start].startByte,
			End:   fileLines[r.end].endByte,
		})
	}
	return out
}

func loadPythonReadSource(
	ctx context.Context,
	tc tools.ToolContext,
	roots []pythondocuments.HostRootConfig,
	rootSpecs []pythondocuments.RootSpec,
	rec pythondocuments.DocumentReadRecord,
) (displayPath string, pin toolcontract.SourcePin, raw []byte, ok bool) {
	relSlash := filepath.ToSlash(rec.Target.RelPath)
	if rec.Revision.UnsavedDraft && rec.Revision.DocumentID != "" {
		docs, hasDocs := tools.ProjectDocuments(tc)
		if !hasDocs {
			return "", toolcontract.SourcePin{}, nil, false
		}
		file, err := docs.DraftFile(ctx, tc.Identity.ProjectID, rec.Revision.DocumentID, rec.Revision.Version)
		if err != nil || len(file.Bytes) == 0 || int64(len(file.Bytes)) > sourceblob.MaxRevisionContentBytes {
			return "", toolcontract.SourcePin{}, nil, false
		}
		raw = file.Bytes
		sha := textfile.SHA256(raw)
		displayPath = pythonReadDisplayPath(tc, rec.Target.RootID, relSlash)
		pin = toolcontract.SourcePin{
			SourceID:       "document:" + rec.Revision.DocumentID,
			Revision:       strconv.FormatInt(rec.Revision.Version, 10),
			SHA256:         sha,
			StartByte:      0,
			EndByte:        int64(len(raw)),
			Representation: toolcontract.OriginalEncodedBytes,
		}
		return displayPath, pin, raw, true
	}
	if rec.Revision.DiskSHA256 == "" {
		return "", toolcontract.SourcePin{}, nil, false
	}
	sourceID := "disk:" + rec.Target.RootID + "/" + relSlash
	var diskRoot, diskRel string
	if loc, resolved := tc.ResolveSourceCapture(sourceID); resolved {
		diskRoot, diskRel, displayPath = loc.Disk.Root, loc.Disk.Rel, loc.DisplayPath
	} else {
		rootDir, found := pythonRootDir(roots, rootSpecs, rec.Target.RootID, rec.Target.Branch)
		if !found {
			return "", toolcontract.SourcePin{}, nil, false
		}
		diskRoot, diskRel, displayPath = rootDir, filepath.FromSlash(relSlash), relSlash
	}
	file, err := projectpaths.OpenForHost(diskRoot, diskRel)
	if err != nil {
		return "", toolcontract.SourcePin{}, nil, false
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > sourceblob.MaxRevisionContentBytes {
		return "", toolcontract.SourcePin{}, nil, false
	}
	size := info.Size()
	buf := make([]byte, size+1)
	n, err := io.ReadFull(io.LimitReader(file, size+1), buf)
	if int64(n) != size || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
		return "", toolcontract.SourcePin{}, nil, false
	}
	raw = buf[:n]
	if textfile.SHA256(raw) != rec.Revision.DiskSHA256 {
		return "", toolcontract.SourcePin{}, nil, false
	}
	if displayPath == "" {
		displayPath = relSlash
	}
	pin = toolcontract.SourcePin{
		SourceID:       sourceID,
		Revision:       "sha256:" + rec.Revision.DiskSHA256,
		SHA256:         rec.Revision.DiskSHA256,
		StartByte:      0,
		EndByte:        int64(len(raw)),
		Representation: toolcontract.OriginalEncodedBytes,
	}
	return displayPath, pin, raw, true
}

func pythonRootDir(roots []pythondocuments.HostRootConfig, rootSpecs []pythondocuments.RootSpec, rootID, branch string) (string, bool) {
	for _, s := range rootSpecs {
		if s.ID == rootID && s.Branch == branch && s.PhysicalDir != "" {
			return filepath.FromSlash(s.PhysicalDir), true
		}
	}
	for _, s := range rootSpecs {
		if s.ID == rootID && s.PhysicalDir != "" {
			return filepath.FromSlash(s.PhysicalDir), true
		}
	}
	for _, r := range roots {
		if r.ID == rootID && r.Branch == branch && r.Dir != "" {
			return r.Dir, true
		}
	}
	for _, r := range roots {
		if r.ID == rootID && r.Dir != "" {
			return r.Dir, true
		}
	}
	return "", false
}

func pythonReadDisplayPath(tc tools.ToolContext, rootID, relSlash string) string {
	if loc, ok := tc.ResolveSourceCapture("disk:" + rootID + "/" + relSlash); ok && loc.DisplayPath != "" {
		return loc.DisplayPath
	}
	return relSlash
}

// splitDeliveredRanges aligns byte ranges to UTF-8 rune boundaries within raw
// and splits ranges larger than the capture cap on newline boundaries.
func splitDeliveredRanges(raw []byte, ranges []pythondocuments.ByteRange) []pythondocuments.ByteRange {
	size := int64(len(raw))
	if size == 0 || len(ranges) == 0 {
		return nil
	}
	cleaned := make([]pythondocuments.ByteRange, 0, len(ranges))
	for _, r := range ranges {
		start := max(r.Start, 0)
		end := min(r.End, size)
		for start < end && !utf8.RuneStart(raw[start]) {
			start++
		}
		for end > start && end < size && !utf8.RuneStart(raw[end]) {
			end--
		}
		if end > start {
			cleaned = append(cleaned, pythondocuments.ByteRange{Start: start, End: end})
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	const capBytes = int64(evidence.EvidenceCaptureBodyCapBytes)
	var out []pythondocuments.ByteRange
	for _, r := range cleaned {
		for cur := r.Start; cur < r.End; {
			end := min(cur+capBytes, r.End)
			if end < r.End {
				if nl := bytes.LastIndexByte(raw[cur:end], '\n'); nl >= 0 {
					end = cur + int64(nl) + 1
				} else {
					for end > cur && !utf8.RuneStart(raw[end]) {
						end--
					}
				}
			}
			if end <= cur {
				break
			}
			out = append(out, pythondocuments.ByteRange{Start: cur, End: end})
			cur = end
		}
	}
	return out
}
