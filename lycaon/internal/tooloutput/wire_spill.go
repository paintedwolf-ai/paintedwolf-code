package tooloutput

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// InjectWireSpillPath sets wire_spill_path on the JSON object body while preserving
// handle prefix and host banner suffix. Non-allowlisted paths are ignored so abs
// host leaks cannot re-enter the wire.
func InjectWireSpillPath(content, relPath string) string {
	relPath = strings.TrimSpace(relPath)
	if !IsAgentWireSpillRel(relPath) {
		return content
	}
	prefix, body, suffix, ok := hostmarker.SplitToolJSONBody(content)
	if !ok {
		return content
	}
	var obj map[string]any
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&obj); err != nil {
		return content
	}
	if retained := SpillPaths(content); len(retained) > 0 {
		obj["wire_spill_paths"] = retained
	}
	obj["wire_spill_path"] = relPath
	out, err := literaljson.Marshal(obj)
	if err != nil {
		return content
	}
	return prefix + string(out) + suffix
}

// OutputViewMetadata describes a materialized session output view exposed on
// a shortened structured tool result envelope.
type OutputViewMetadata struct {
	OutputPath     string
	Representation string
	Complete       bool
	RetainedBytes  int64
	OriginalBytes  int64
}

// IsSessionOutputResultPath reports whether path is a valid structured
// @output/results/<host-id>/body.{txt,json} view address.
func IsSessionOutputResultPath(path string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(path), "@output/results/")
	if !ok {
		return false
	}
	hostID, leaf, ok := strings.Cut(rest, "/")
	if !ok || hostID == "" || hostID == "." || hostID == ".." || strings.ContainsAny(hostID, `/\`) || strings.ContainsRune(hostID, 0) {
		return false
	}
	return leaf == "body.txt" || leaf == "body.json"
}

// NameOutputView names a kept result's path in the reply: as a field of a JSON
// object, and on a last line of its own otherwise. Text that only contains JSON
// is somebody's content and is not edited.
func NameOutputView(content string, meta OutputViewMetadata) string {
	if json.Valid([]byte(content)) {
		if named := InjectOutputView(content, meta); named != content {
			return named
		}
	}
	return strings.TrimRight(content, "\n") + "\noutput_path: " + meta.OutputPath + "\n"
}

// InjectOutputView sets output_path and its representation, completeness, and
// retained length on the JSON object body while preserving handle prefix and
// host banner suffix.
func InjectOutputView(content string, meta OutputViewMetadata) string {
	outputPath := strings.TrimSpace(meta.OutputPath)
	if !IsSessionOutputResultPath(outputPath) {
		return content
	}
	prefix, body, suffix, ok := hostmarker.SplitToolJSONBody(content)
	if !ok {
		return content
	}
	var obj map[string]any
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&obj); err != nil {
		return content
	}
	delete(obj, "wire_spill_path")
	obj["output_path"] = outputPath
	if meta.Representation != "" {
		obj["output_representation"] = meta.Representation
	}
	obj["output_complete"] = meta.Complete
	if meta.RetainedBytes > 0 {
		obj["output_bytes"] = meta.RetainedBytes
	}
	if !meta.Complete && meta.OriginalBytes > 0 {
		obj["original_bytes"] = meta.OriginalBytes
	}
	out, err := literaljson.Marshal(obj)
	if err != nil {
		return content
	}
	return prefix + string(out) + suffix
}
