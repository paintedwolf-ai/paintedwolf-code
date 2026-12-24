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

// InjectOutputPath names a session file on the JSON object body in place of the
// stored text's address, preserving handle prefix and host banner suffix.
func InjectOutputPath(content, outputPath string) string {
	return injectOutput(content, outputPath, nil)
}

// InjectOutputView names a session file like InjectOutputPath and adds its
// representation, completeness, and retained length.
func InjectOutputView(content string, meta OutputViewMetadata) string {
	return injectOutput(content, meta.OutputPath, func(obj map[string]any) {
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
	})
}

func injectOutput(content, outputPath string, describe func(map[string]any)) string {
	outputPath = strings.TrimSpace(outputPath)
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
	if describe != nil {
		describe(obj)
	}
	out, err := literaljson.Marshal(obj)
	if err != nil {
		return content
	}
	return prefix + string(out) + suffix
}
