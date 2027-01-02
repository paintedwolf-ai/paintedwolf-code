package startupprotocol

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/shellcontract"
)

func tokenFrame(token string) []byte {
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(token)))
	return append(frame, token...)
}

func TestReadAPITokenFrameReadsOneFrame(t *testing.T) {
	t.Parallel()
	stream := bytes.NewReader(append(tokenFrame("abc-DEF_123"), "shutdown\n"...))
	token, err := ReadAPITokenFrame(stream)
	if err != nil || token != "abc-DEF_123" {
		t.Fatalf("token = %q, %v", token, err)
	}
	if err := ReadControlShutdown(stream); err != nil {
		t.Fatalf("frame after the token: %v", err)
	}
}

func TestReadAPITokenFrameRefusesMalformedFrames(t *testing.T) {
	t.Parallel()
	limit := shellcontract.Values.APITokenMaxBytes
	if limit != 512 {
		t.Fatalf("shared api_token_max_bytes = %d, want 512", limit)
	}
	fullAtLimit := strings.Repeat("x", limit)
	fullOverLimit := strings.Repeat("x", limit+1)
	for name, frame := range map[string][]byte{
		"empty stream":        nil,
		"short length":        {0, 0},
		"zero length":         tokenFrame(""),
		"oversized header":    binary.BigEndian.AppendUint32(nil, uint32(limit+1)),
		"full 513-byte frame": tokenFrame(fullOverLimit),
		"truncated":           tokenFrame("abcdef")[:7],
		"space":               tokenFrame("abc def"),
		"newline":             tokenFrame("abc\n"),
		"non-ascii byte":      tokenFrame("abc\xff"),
	} {
		if token, err := ReadAPITokenFrame(bytes.NewReader(frame)); err == nil {
			t.Fatalf("%s accepted as %q", name, token)
		}
	}
	got, err := ReadAPITokenFrame(bytes.NewReader(tokenFrame(fullAtLimit)))
	if err != nil {
		t.Fatalf("full %d-byte token refused: %v", limit, err)
	}
	if got != fullAtLimit {
		t.Fatalf("full %d-byte token length = %d, want %d", limit, len(got), len(fullAtLimit))
	}
}
