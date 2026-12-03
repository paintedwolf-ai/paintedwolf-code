package nativegen

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

type outputDecoder struct {
	allowed        map[string]bool
	calls          []api.ToolCall
	body           strings.Builder
	literal        strings.Builder
	inCall         bool
	quoted         bool
	bytes          int
	callStartBytes int
	allowThought   bool
	channel        bool
	header         string
	reasoning      string
	position       int
	controls       []OutputControl
	provider       string
	model          string
	schema         bool
}

func newOutputDecoder(req modelcall.CompletionRequest) *outputDecoder {
	d := &outputDecoder{allowed: make(map[string]bool), schema: req.ResponseFormat != nil}
	if req.ToolsCallable() && req.ResponseFormat == nil {
		for _, tool := range req.Tools {
			d.allowed[tool.Name] = true
		}
	}
	return d
}

func (d *outputDecoder) text(text string) string {
	if d.quoted {
		d.literal.WriteString(text)
	} else if d.inCall {
		d.body.WriteString(text)
	} else {
		return text
	}
	return ""
}

func (d *outputDecoder) step(token *uint32, text string) (string, error) {
	d.observe(token)
	d.bytes += len(text)
	if d.bytes > 4<<20 || d.body.Len()+d.literal.Len() > 1<<20 {
		return "", d.protocolError("output_bound")
	}
	if handled, visible, err := d.channelStep(token, text); handled {
		return visible, err
	}
	if token == nil {
		return d.text(text), nil
	}
	marker := ""
	switch *token {
	case 48:
		marker = "<|tool_call>"
	case 49:
		marker = "<tool_call|>"
	case 52:
		if d.schema {
			return "", d.protocolError("unexpected_control")
		}
		if d.inCall {
			marker = `<|"|>`
		}
	case 0, 1, 2, 3, 4, 46, 47, 50, 51, 98, 100, 101, 105, 106:
		return "", d.protocolError("unexpected_control")
	}
	if marker == "" {
		return d.text(text), nil
	}
	prefix, ok := strings.CutSuffix(text, marker)
	if !ok {
		return "", d.protocolError("decoding_mismatch")
	}
	visible := d.text(prefix)
	switch *token {
	case 48:
		if len(d.calls) >= 64 {
			return "", d.protocolError("output_bound")
		}
		if d.inCall || len(d.allowed) == 0 {
			return "", d.protocolError("tool_boundary")
		}
		d.inCall = true
		d.callStartBytes = d.bytes
		d.body.Reset()
	case 49:
		if !d.inCall || d.quoted {
			return "", d.protocolError("tool_boundary")
		}
		if err := d.finishCall(false); err != nil {
			return "", err
		}
	case 52:
		if d.quoted {
			encoded, err := json.Marshal(d.literal.String())
			if err != nil {
				return "", err
			}
			d.body.Write(encoded)
			d.literal.Reset()
		}
		d.quoted = !d.quoted
	}
	return visible, nil
}

func (d *outputDecoder) finishCall(truncated bool) error {
	body := strings.TrimSpace(d.body.String())
	if truncated && !strings.Contains(body, "{") {
		for name := range d.allowed {
			if strings.HasPrefix("call:"+name+"{", body) {
				return nil
			}
		}
	}
	body, ok := strings.CutPrefix(body, "call:")
	brace := strings.IndexByte(body, '{')
	if !ok || brace < 1 {
		return d.protocolError("tool_header")
	}
	name := strings.TrimSpace(body[:brace])
	if !d.allowed[name] {
		return d.protocolError("tool_not_offered")
	}
	call := api.ToolCall{ID: providerwire.NewToolCallID(), Name: name, ArgsTruncated: truncated}
	if !truncated {
		args, err := parseArguments(body[brace:])
		call.Args, call.ArgsMalformed = args, err != nil
	}
	d.calls = append(d.calls, call)
	d.inCall = false
	d.body.Reset()
	return nil
}

// describeTruncatedTool records only a registered name and lengths. Argument
// content stays inside the decoder and the unfinished batch cannot execute.
func (d *outputDecoder) describeTruncatedTool(err *failure.ProviderOutputTruncatedError) string {
	if !d.inCall {
		return ""
	}
	err.ToolCallTruncated = true
	err.NoAutomaticRetry = true
	err.NoCallsReleased = true
	header, _, complete := strings.Cut(d.body.String(), "{")
	name, ok := strings.CutPrefix(header, "call:")
	if !complete || !ok || !d.allowed[name] {
		return "header"
	}
	err.ToolName = name
	err.ToolArgsBytes = d.bytes - d.callStartBytes - len(header)
	if d.quoted {
		return "quoted_argument"
	}
	return "arguments"
}

func (d *outputDecoder) finish(lengthCapped bool) ([]api.ToolCall, error) {
	if d.channel && !lengthCapped {
		return nil, d.protocolError("unfinished_channel")
	}
	if d.inCall {
		if !lengthCapped {
			return nil, d.protocolError("unfinished_tool")
		}
		if err := d.finishCall(true); err != nil {
			return nil, err
		}
	}
	return d.calls, nil
}
