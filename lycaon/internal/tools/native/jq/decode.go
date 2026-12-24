package jq

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/mikefarah/yq/v4/pkg/yqlib"
	"gopkg.in/op/go-logging.v1"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

const maxDocumentDepth = 32

var (
	errDocumentDepthExceeded = errors.New("document depth exceeded")
	silenceYqlibLogging      sync.Once
)

type documentFormat struct {
	priority   int
	extensions []string
	parse      func(string) (editDocument, error)
}

// Auto detection tries concrete decoders in priority order.
var documentFormats = map[string]documentFormat{
	"auto": {},
	"json": {1, []string{".json"}, parseJSONEdit},
	"yaml": {2, []string{".yaml", ".yml"}, func(text string) (editDocument, error) { return parseYAMLEdit(text) }},
	"toml": {3, []string{".toml"}, parseTOMLEdit},
}

func formatsByPriority() []string {
	return slices.SortedFunc(maps.Keys(documentFormats), func(a, b string) int {
		return cmp.Compare(documentFormats[a].priority, documentFormats[b].priority)
	})
}

func parseFormat(explicit string) (string, error) {
	format := strings.ToLower(strings.TrimSpace(explicit))
	if format == "" {
		return "auto", nil
	}
	if _, ok := documentFormats[format]; ok {
		return format, nil
	}
	return "", safecmd.Reject(policycode.JqFormatInvalid, map[string]any{
		"format":  explicit,
		"allowed": strings.Join(formatsByPriority(), ", "),
	})
}

// DetectFormat resolves explicit formats before considering the extension.
func DetectFormat(path, explicit string) (string, error) {
	resolved, err := parseFormat(explicit)
	if err != nil || resolved != "auto" {
		return resolved, err
	}
	ext := strings.ToLower(filepath.Ext(path))
	for name, decoder := range documentFormats {
		if slices.Contains(decoder.extensions, ext) {
			return name, nil
		}
	}
	return "auto", nil
}

// DecodeYAMLStream returns all documents in source order.
func DecodeYAMLStream(data []byte) ([]any, error) {
	silenceYqlibLogging.Do(func() {
		logging.SetLevel(logging.ERROR, "yq-lib")
	})
	var inputs []any
	err := WithYqlib(func() (err error) {
		inputs, err = decodeYAMLStream(data)
		return err
	})
	return inputs, err
}

func decodeYAMLStream(data []byte) ([]any, error) {
	docs, err := yqlib.ReadDocuments(NewDocumentBound(bytes.NewReader(data), "yaml"), yqlib.NewYamlDecoder(yqlib.ConfiguredYamlPreferences))
	if err != nil {
		return nil, err
	}
	if docs == nil || docs.Len() == 0 {
		return nil, errors.New("no document in file")
	}
	var inputs []any
	var resolved resolution
	for e := docs.Front(); e != nil; e = e.Next() {
		node, ok := e.Value.(*yqlib.CandidateNode)
		if !ok || node == nil {
			continue
		}
		if err := resolved.add(node, 1); err != nil {
			return nil, err
		}
		v, err := candidateToAny(node)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, v)
	}
	if len(inputs) == 0 {
		return nil, errors.New("no document in file")
	}
	return inputs, nil
}

func candidateToAny(node *yqlib.CandidateNode) (any, error) {
	raw, err := node.MarshalJSON()
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, io.EOF
	}
	return decodeJSONValue(raw)
}

// DecodeJSONStream preserves integer identity across JSON values.
func DecodeJSONStream(data []byte) ([]any, error) {
	stream := NewValueStream(bytes.NewReader(data))
	var out []any
	for {
		v, err := stream.Decode()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, errors.New("no JSON value in document")
	}
	return out, nil
}
