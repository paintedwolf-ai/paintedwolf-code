package store

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// evidenceSummarizeCommit mints summarize#1..#N per anchor, then assigns the parent
// tool record the next ordinal so anchor handles match the wire fixture.
func evidenceSummarizeCommit(roots evidence.CitationRoots, content string, rec evidence.Record, startOrdinal int) (parentHandle string, patched string, children []evidence.Record) {
	ordinalCursor := map[string]int{rec.Kind: startOrdinal - 1}
	nextOrdinal := func(kind string) int {
		ordinalCursor[kind]++
		return ordinalCursor[kind]
	}
	patched, children = mintToolHighlightRecords(roots, toolcontract.ToolSummarize, content, nextOrdinal)
	parentOrd := startOrdinal
	if len(children) > 0 {
		parentOrd = startOrdinal + len(children)
	}
	return evidence.FormatHandle(rec.Kind, parentOrd), patched, children
}

// evidenceCaptureFilmstripCommit mints page#1..#N per frame (with frame_index), then
// assigns the parent aggregate capture the next ordinal (summarize-style).
func evidenceCaptureFilmstripCommit(content string, rec evidence.Record, startOrdinal int) (parentHandle string, patched string, children []evidence.Record) {
	ordinalCursor := map[string]int{rec.Kind: startOrdinal - 1}
	nextOrdinal := func(kind string) int {
		ordinalCursor[kind]++
		return ordinalCursor[kind]
	}
	patched, children = mintCaptureFrameHighlightRecords(content, nextOrdinal)
	parentOrd := startOrdinal
	if len(children) > 0 {
		parentOrd = startOrdinal + len(children)
	}
	return evidence.FormatHandle(rec.Kind, parentOrd), patched, children
}

func mintCaptureFrameHighlightRecords(content string, nextOrdinal func(kind string) int) (patched string, records []evidence.Record) {
	highlights := evidence.CaptureFrameHighlightRecords(content)
	if len(highlights) == 0 {
		return content, nil
	}
	handles := make([]string, 0, len(highlights))
	for _, rec := range highlights {
		ord := nextOrdinal(rec.Kind)
		handle := evidence.FormatHandle(rec.Kind, ord)
		rec.Handle = handle
		records = append(records, rec)
		handles = append(handles, handle)
	}
	patchedOut, err := evidence.PatchCaptureFrameHandles(content, handles)
	if err != nil || strings.TrimSpace(patchedOut) == "" {
		return content, records
	}
	return patchedOut, records
}

// highlightMinter parses one tool's own result format into highlight records
// and writes their handles back into it.
type highlightMinter struct {
	mint  func(evidence.CitationRoots, string) []evidence.Record
	patch func(content string, handles []string) (string, error)
}

// highlightMinters are keyed by tool identity: each parses that tool's output.
var highlightMinters = map[string]highlightMinter{
	toolcontract.ToolRead:      {evidence.ReadHighlightRecords, evidence.PatchReadHighlightHandles},
	toolcontract.ToolListDir:   {evidence.ListHighlightRecords, evidence.PatchReadHighlightHandles},
	toolcontract.ToolGrep:      {evidence.GrepHighlightRecords, evidence.PatchReadHighlightHandles},
	toolcontract.ToolFind:      {evidence.FindHighlightRecords, evidence.PatchReadHighlightHandles},
	toolcontract.ToolSummarize: {evidence.SummarizeAnchorHighlightRecords, evidence.PatchSummarizeAnchorHandles},
}

func mintToolHighlightRecords(roots evidence.CitationRoots, toolName, content string, nextOrdinal func(kind string) int) (patched string, records []evidence.Record) {
	minter, ok := highlightMinters[strings.ToLower(strings.TrimSpace(toolName))]
	if !ok {
		return content, nil
	}
	highlights := minter.mint(roots, content)
	if len(highlights) == 0 {
		return content, nil
	}
	handles := make([]string, 0, len(highlights))
	for _, rec := range highlights {
		ord := nextOrdinal(rec.Kind)
		handle := evidence.FormatHandle(rec.Kind, ord)
		rec.Handle = handle
		records = append(records, rec)
		handles = append(handles, handle)
	}
	patchedOut, err := minter.patch(content, handles)
	if err != nil || strings.TrimSpace(patchedOut) == "" {
		return content, records
	}
	return patchedOut, records
}
