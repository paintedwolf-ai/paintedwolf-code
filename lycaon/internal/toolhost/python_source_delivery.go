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

// recordPythonSourceDeliveries commits workspace file reads that Python
// actually delivered to guest code as observed read# evidence handles, and
// tags the call's result with each handle and line range just as command does.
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
	for _, rec := range reads {
		if rec.BytesDeliveredToGuest <= 0 || len(rec.DeliveredRanges) == 0 || rec.Target.Namespace != pythonruntime.NamespaceWorkspace || rec.Revision.Absent {
			continue
		}
		displayPath, pin, raw, ok := loadPythonReadSource(ctx, tc, roots, rootSpecs, rec)
		if !ok || !utf8.Valid(raw) {
			continue
		}
		for _, rng := range splitDeliveredRanges(raw, rec.DeliveredRanges) {
			deliveryID := fmt.Sprintf("python:%s:%d:%d", rec.OperationID, rng.Start, rng.End)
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

// splitDeliveredRanges coalesces overlapping byte ranges, aligns them to UTF-8
// rune boundaries within raw, and splits ranges larger than the capture cap on
// newline boundaries so every read line is recorded cleanly.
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
	const capBytes = int64(evidence.EvidenceCaptureBodyCapBytes)
	var out []pythondocuments.ByteRange
	for _, r := range merged {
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
