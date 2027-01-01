package toolpresentation

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ReleasedSourceHistory is the released tool whose stored results hold versions
// of files. No current tool has the name.
const ReleasedSourceHistory = "source_history"

// SourceVersion carries the source window and metadata visible in the provider request.
type SourceVersion struct {
	Metadata                    []byte
	Text, Path, Version, Suffix string
	Start, End                  int
}

// ProjectSourceHistoryVersion recognizes an exact version result with a host receipt.
func ProjectSourceHistoryVersion(content string) (SourceVersion, bool) {
	prefix, body, suffix, ok := hostmarker.SplitToolJSONBody(content)
	if !ok || prefix != "" {
		return SourceVersion{}, false
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &metadata) != nil {
		return SourceVersion{}, false
	}
	var receipt struct {
		Tool string `json:"tool"`
	}
	var mode string
	if json.Unmarshal(metadata["receipt"], &receipt) != nil || receipt.Tool != ReleasedSourceHistory ||
		json.Unmarshal(metadata["mode"], &mode) != nil || mode != "version" {
		return SourceVersion{}, false
	}
	version, ok := numberedSourceBlock(metadata, "content")
	if !ok {
		return SourceVersion{}, false
	}
	encoded, err := literaljson.Marshal(metadata)
	if err != nil {
		return SourceVersion{}, false
	}
	_ = json.Unmarshal(metadata["version_id"], &version.Version)
	version.Metadata = encoded
	version.Suffix = suffix
	return version, true
}

// numberedSourceBlock decodes the host's numbered-source format held under key and removes it from block.
func numberedSourceBlock(block map[string]json.RawMessage, key string) (SourceVersion, bool) {
	var content string
	var start, end int
	if json.Unmarshal(block[key], &content) != nil || json.Unmarshal(block["end_line"], &end) != nil {
		return SourceVersion{}, false
	}
	if json.Unmarshal(block["offset"], &start) != nil || start <= 0 {
		if json.Unmarshal(block["start_line"], &start) != nil {
			return SourceVersion{}, false
		}
	}
	if start <= 0 || end < start {
		return SourceVersion{}, false
	}
	lines := strings.Split(content, "\n")
	if end-start+1 != len(lines) {
		return SourceVersion{}, false
	}
	for i, line := range lines {
		prefix := fmt.Sprintf("%6d: ", start+i)
		if !strings.HasPrefix(line, prefix) {
			return SourceVersion{}, false
		}
		lines[i] = strings.TrimPrefix(line, prefix)
	}
	delete(block, key)
	result := SourceVersion{Text: strings.Join(lines, "\n"), Start: start, End: end}
	_ = json.Unmarshal(block["path"], &result.Path)
	return result, true
}
