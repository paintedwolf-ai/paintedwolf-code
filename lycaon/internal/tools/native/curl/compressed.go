package curl

import (
	"bytes"
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func decodeContent(headers []outboundhttp.Header, body []byte, maximum int64) ([]byte, error) {
	decoded, err := outboundhttp.DecodeContent(headers, bytes.NewReader(body), maximum)
	if err == nil {
		defer func() { _ = decoded.Close() }()
		body, err = io.ReadAll(decoded)
	}
	if err == nil {
		return body, nil
	}
	var large *outboundhttp.BodyTooLargeError
	if errors.As(err, &large) {
		return nil, &toolrejection.ToolReject{Code: policycode.CommandLimitExceeded, Data: map[string]any{"limit_id": "stream_bytes", "resource_unit": "bytes", "maximum": maximum, "observed": maximum + 1}}
	}
	return nil, &curlFailure{code: 61, message: err.Error(), certainty: toolcontract.EffectCompleted, cause: err}
}
