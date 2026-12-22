package jq

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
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

type documentDecoder struct {
	priority   int
	extensions []string
	decode     func([]byte) ([]any, error)
}

// Auto detection tries concrete decoders in priority order.
var documentFormats = map[string]documentDecoder{
	"auto": {},
	"json": {1, []string{".json"}, decodeJSONStream},
	"yaml": {2, []string{".yaml", ".yml"}, func(data []byte) ([]any, error) {
		return decodeYqlibDocuments(data, yqlib.NewYamlDecoder(yqlib.ConfiguredYamlPreferences))
	}},
	"toml": {3, []string{".toml"}, func(data []byte) ([]any, error) {
		return decodeYqlibDocuments(data, yqlib.NewTomlDecoder())
	}},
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

// DecodeDocuments decodes every document, preserving integer identity.
func DecodeDocuments(data []byte, format string) ([]any, string, error) {
	decoder, ok := documentFormats[format]
	if !ok {
		return nil, "", fmt.Errorf("unsupported format %q", format)
	}
	if format != "auto" {
		inputs, err := decoder.decode(data)
		return inputs, format, err
	}
	for _, name := range formatsByPriority() {
		if name == "auto" {
			continue
		}
		if inputs, err := documentFormats[name].decode(data); err == nil {
			return inputs, name, nil
		}
	}
	return nil, "", errors.New("could not parse document in any supported format")
}

func decodeYqlibDocuments(data []byte, decoder yqlib.Decoder) ([]any, error) {
	silenceYqlibLogging.Do(func() {
		logging.SetLevel(logging.ERROR, "yq-lib")
	})
	docs, err := yqlib.ReadDocuments(bytes.NewReader(data), decoder)
	if err != nil {
		return nil, err
	}
	if docs == nil || docs.Len() == 0 {
		return nil, errors.New("no document in file")
	}
	var inputs []any
	for e := docs.Front(); e != nil; e = e.Next() {
		node, ok := e.Value.(*yqlib.CandidateNode)
		if !ok || node == nil {
			continue
		}
		if candidateDepth(node) > maxDocumentDepth {
			return nil, errDocumentDepthExceeded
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

func candidateDepth(n *yqlib.CandidateNode) int {
	if n == nil {
		return 0
	}
	maxChild := 0
	for _, c := range n.Content {
		if d := candidateDepth(c); d > maxChild {
			maxChild = d
		}
	}
	return maxChild + 1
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

func decodeJSONStream(data []byte) ([]any, error) {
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
