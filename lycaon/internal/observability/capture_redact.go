package observability

import (
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// CaptureRedactor applies the runtime secret catalog to captured text.
type CaptureRedactor func(string) string

// RedactCaptureText strips secrets from captured text.
func RedactCaptureText(s string) string {
	captureRedactorMu.Lock()
	var fn CaptureRedactor
	if activeCaptureRedactor != nil {
		fn = activeCaptureRedactor.fn
	}
	captureRedactorMu.Unlock()
	return redactCaptureText(s, fn)
}

func redactCaptureText(s string, catalogRedactor CaptureRedactor) string {
	if s == "" {
		return s
	}
	s = redactCaptureFloor(s)
	if catalogRedactor != nil {
		return catalogRedactor(s)
	}
	return s
}

// redactCaptureFloor covers named fields before catalog screening.
func redactCaptureFloor(s string) string {
	s = RedactString(s)
	s = jsonSecretFieldRE.ReplaceAllString(s, `"$1":"`+redacted+`"`)
	return redactNamedValues(s, jsonNamedValueRE, redacted+`"`)
}

// RedactCaptureJSON structurally scrubs a complete body before catalog screening.
func RedactCaptureJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	return RedactCaptureText(string(ScrubJSON(raw)))
}

// RedactCaptureValue scrubs a structured capture value.
func RedactCaptureValue(value any) any {
	return api.MapText(ScrubValue(value), "", captureText{})
}

// captureText applies the capture floor and catalog to every string.
type captureText struct{}

func (captureText) Text(_, _, value string) string { return RedactCaptureText(value) }

// Whole drops a byte-exact value when any of its text would be rewritten.
func (captureText) Whole(_ string, values []string) bool {
	for _, value := range values {
		if RedactCaptureText(value) != value {
			return true
		}
	}
	return false
}

// captureScreen also scrubs each decoded object by key name, as ScrubValue does.
type captureScreen struct{ captureText }

// Object scrubs secret-named keys before the strings are screened.
func (captureScreen) Object(_ string, value map[string]any) map[string]any {
	scrubbed, _ := ScrubValue(value).(map[string]any)
	return scrubbed
}

// RedactMessagesForCapture copies messages and scrubs captured content.
func RedactMessagesForCapture(msgs []api.Message) []api.Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := messageview.RedactMessages(msgs)
	for i := range out {
		out[i] = api.MapText(out[i], "", captureScreen{})
	}
	return out
}
