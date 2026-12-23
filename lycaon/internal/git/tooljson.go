package git

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/literaljson"
)

// DiffToolEntry carries one file; DiffTruncated marks hunks cut at a line boundary.
type DiffToolEntry struct {
	DiffSpillPath string `json:"diff_spill_path,omitempty"`
	DiffLines     int    `json:"diff_lines,omitempty"`
	Path          string `json:"path"`
	Insertions    int    `json:"insertions"`
	Deletions     int    `json:"deletions"`
	Untracked     bool   `json:"untracked,omitempty"`
	Diff          string `json:"diff,omitempty"`
	DiffBytes     int    `json:"diff_bytes,omitempty"`
	DiffTruncated bool   `json:"diff_truncated,omitempty"`
}

// DiffToolResponse carries one bounded file page and echoes the comparison inputs.
type DiffToolResponse struct {
	WireSpillPath  string          `json:"wire_spill_path,omitempty"`
	Available      bool            `json:"available"`
	Stat           bool            `json:"stat,omitempty"`
	Staged         bool            `json:"staged,omitempty"`
	BaseRef        string          `json:"base_ref,omitempty"`
	HeadRef        string          `json:"head_ref,omitempty"`
	BaseOID        string          `json:"base_oid,omitempty"`
	HeadOID        string          `json:"head_oid,omitempty"`
	Paths          []string        `json:"paths,omitempty"`
	Untracked      bool            `json:"untracked,omitempty"`
	Offset         int             `json:"offset"`
	Limit          int             `json:"limit"`
	MaxBytes       int             `json:"max_bytes,omitempty"`
	Files          []DiffToolEntry `json:"files"`
	FilesTotal     int             `json:"files_total"`
	FilesTruncated bool            `json:"files_truncated"`
	NextOffset     *int            `json:"next_offset,omitempty"`
	Error          string          `json:"error,omitempty"`
}

// MarshalDiffToolResponse encodes a git_diff page.
func MarshalDiffToolResponse(resp DiffToolResponse) (string, error) {
	resp.Available = true
	if resp.Files == nil {
		resp.Files = []DiffToolEntry{}
	}
	raw, err := literaljson.Marshal(resp)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// FitDiffPage keeps whole entries and clips an oversized first entry at a line boundary.
func FitDiffPage(entries []DiffToolEntry, maxBytes int) ([]DiffToolEntry, bool) {
	for i := range entries {
		entries[i].DiffBytes = len(entries[i].Diff)
	}
	if maxBytes <= 0 {
		return entries, false
	}
	used := 0
	for i := range entries {
		size := len(entries[i].Diff)
		if used+size <= maxBytes {
			used += size
			continue
		}
		if i > 0 {
			return entries[:i], true
		}
		entries[0].Diff = cutAtLine(entries[0].Diff, maxBytes)
		entries[0].DiffTruncated = true
		return entries[:1], len(entries) > 1
	}
	return entries, false
}

// cutAtLine keeps at most maxBytes of text, ending on a whole line when one fits.
func cutAtLine(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	cut := text[:maxBytes]
	if idx := strings.LastIndexByte(cut, '\n'); idx > 0 {
		return cut[:idx+1]
	}
	return cut
}

// CommitStaging separates staged paths from excluded work.
type CommitStaging struct {
	Paths []string
	// Excluded is a bounded sample; ExcludedCount is exact.
	Excluded      []string
	ExcludedCount int
}
